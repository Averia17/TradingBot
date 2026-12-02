[CmdletBinding()]
param(
    [Parameter(Mandatory)][string] $StageDirectory,
    [Parameter(Mandatory)][ValidatePattern('^[0-9a-f]{64}$')][string] $ExpectedManifestSha256,
    [Parameter(Mandatory)][string] $ReaderSid,
    [switch] $ValidateOnly
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) {
    throw 'Production configuration provisioning requires Windows.'
}
$admin = [Security.Principal.SecurityIdentifier]::new('S-1-5-32-544')
$system = [Security.Principal.SecurityIdentifier]::new('S-1-5-18')
$reader = [Security.Principal.SecurityIdentifier]::new($ReaderSid)
if (-not $reader.IsAccountSid()) { throw 'ReaderSid must identify the executor user account.' }
if (-not $ValidateOnly) {
    $principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
    if (-not $principal.IsInRole($admin)) { throw 'Provisioning requires an elevated Administrator session.' }
}

# Bind the Win32 calls in memory. Desktop PowerShell's Add-Type can
# compile through the ordinary user's writable temporary directory.
function New-FileHandleApi {
    $name = [Reflection.AssemblyName]::new('TradingBot.ProdConfig')
    $access = [Reflection.Emit.AssemblyBuilderAccess]::Run
    $assembly = if ($PSVersionTable.PSEdition -eq 'Desktop') {
        [AppDomain]::CurrentDomain.DefineDynamicAssembly($name, $access)
    } else {
        [Reflection.Emit.AssemblyBuilder]::DefineDynamicAssembly($name, $access)
    }
    $type = $assembly.DefineDynamicModule($name.Name).DefineType('FileHandle', 'Public, Abstract, Sealed')
    $handleType = [Microsoft.Win32.SafeHandles.SafeFileHandle]
    $imports = @(
        @{ Name = 'CreateFileW'; Result = $handleType; Parameters = [type[]] @(
                [string], [uint32], [uint32], [IntPtr], [uint32], [uint32], [IntPtr]) },
        @{ Name = 'GetFileAttributesW'; Result = [uint32]; Parameters = [type[]] @([string]) },
        @{ Name = 'GetFileInformationByHandleEx'; Result = [bool]; Parameters = [type[]] @(
                $handleType, [int], [IntPtr], [uint32]) }
    )
    foreach ($import in $imports) {
        $method = $type.DefinePInvokeMethod($import.Name, 'kernel32.dll', 'Public, Static, PinvokeImpl',
            [Reflection.CallingConventions]::Standard, $import.Result, $import.Parameters,
            [Runtime.InteropServices.CallingConvention]::Winapi, [Runtime.InteropServices.CharSet]::Unicode)
        $method.SetImplementationFlags($method.GetMethodImplementationFlags() -bor
            [Reflection.MethodImplAttributes]::PreserveSig)
    }
    return $type.CreateType()
}

$handleApi = New-FileHandleApi

function Open-PhysicalHandle([string] $Path, [bool] $Directory, [bool] $VolumeRoot = $false) {
    # FILE_FLAG_OPEN_REPARSE_POINT applies to the last path component.
    # Ancestor handles are held without write/delete sharing by the caller.
    $share = if ($VolumeRoot) { 7 } else { 1 }
    $access = if ($Directory) { 0x80 } else { [uint32] 2147483648 }
    $flags = if ($Directory) { 0x02200000 } else { 0x00200000 }
    $handle = $handleApi::CreateFileW($Path, $access, $share, [IntPtr]::Zero, 3, $flags, [IntPtr]::Zero)
    $marshal = [Runtime.InteropServices.Marshal]
    $info = $marshal::AllocHGlobal(8)
    try {
        # FileAttributeTagInfo has two DWORDs, attributes and the reparse tag.
        if (-not $handle.IsInvalid -and $handleApi::GetFileInformationByHandleEx($handle, 9, $info, 8)) {
            $attributes = [IO.FileAttributes] $marshal::ReadInt32($info)
            if (-not ($attributes -band [IO.FileAttributes]::ReparsePoint) -and
                    [bool] ($attributes -band [IO.FileAttributes]::Directory) -eq $Directory) {
                return $handle
            }
        }
        $handle.Dispose()
        throw 'A staging or destination path is unavailable or is not a physical path.'
    } finally { $marshal::FreeHGlobal($info) }
}

function Open-DirectoryChain([string] $Path, [Collections.Generic.List[IDisposable]] $Handles) {
    $volume = [IO.Path]::GetPathRoot($Path)
    if ($volume -notmatch '^[A-Za-z]:\\$' -or
            [IO.DriveInfo]::new($volume).DriveType -ne [IO.DriveType]::Fixed) { throw 'Use an absolute local drive path.' }
    $Handles.Add((Open-PhysicalHandle $volume $true $true))
    $parent = $volume
    foreach ($part in $Path.Substring($volume.Length).Split('\', [StringSplitOptions]::RemoveEmptyEntries)) {
        $parent = [IO.Path]::Combine($parent, $part)
        $Handles.Add((Open-PhysicalHandle $parent $true))
    }
}

function Open-PhysicalFile([string] $Path) {
    $handle = Open-PhysicalHandle $Path $false
    try { return [IO.FileStream]::new($handle, [IO.FileAccess]::Read) }
    catch { $handle.Dispose(); throw }
}

function Get-StreamSha256([IO.Stream] $Stream) {
    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        $Stream.Position = 0
        return [BitConverter]::ToString($sha.ComputeHash($Stream)).Replace('-', '').ToLowerInvariant()
    } finally { $sha.Dispose() }
}

function Assert-Fields($Object, [string[]] $Fields) {
    if ($null -eq $Object -or $Object -isnot [pscustomobject]) { throw 'Invalid staging manifest shape.' }
    $names = @($Object.PSObject.Properties.Name)
    if ($names.Count -ne $Fields.Count -or @($Fields | Where-Object { $_ -cnotin $names }).Count -ne 0) {
        throw 'Invalid staging manifest fields.'
    }
}

function Read-Manifest([IO.Stream] $Source) {
    if ($Source.Length -eq 0 -or $Source.Length -gt 4MB -or
            (Get-StreamSha256 $Source) -cne $ExpectedManifestSha256) {
        throw 'Staging manifest size or SHA-256 did not match.'
    }
    $Source.Position = 0
    $utf8 = [Text.UTF8Encoding]::new($false, $true)
    $text = [IO.StreamReader]::new($Source, $utf8, $false, 4096, $true)
    try { $parsed = ConvertFrom-Json -InputObject $text.ReadToEnd() }
    catch { throw 'Invalid staging manifest JSON.' }
    finally { $text.Dispose() }
    Assert-Fields $parsed @('schema_version', 'release_id', 'files')
    if ($parsed.schema_version -isnot [string] -or $parsed.schema_version -cne '1' -or
            $parsed.release_id -isnot [string] -or $parsed.release_id -cnotmatch '^release-[a-z0-9][a-z0-9-]{0,73}$' -or
            $parsed.files -isnot [array] -or $parsed.files.Count -eq 0) {
        throw 'Invalid staging manifest version, release name or file list.'
    }
    $paths = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
    foreach ($entry in $parsed.files) {
        Assert-Fields $entry @('relative_path', 'sha256')
        if ($entry.relative_path -isnot [string] -or $entry.sha256 -isnot [string] -or
                $entry.sha256 -cnotmatch '^[0-9a-f]{64}$' -or $entry.relative_path -ieq 'manifest.json') {
            throw 'Invalid staged file metadata.'
        }
        foreach ($segment in $entry.relative_path.Split('/')) {
            if ($segment -notmatch '^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$' -or $segment.EndsWith('.') -or
                    $segment -match '^(CON|PRN|AUX|NUL|COM[1-9]|LPT[1-9])(\.|$)') {
                throw 'Staged file paths must use normal Windows filename components separated by slashes.'
            }
        }
        if (-not $paths.Add($entry.relative_path)) { throw 'Duplicate staging manifest path.' }
    }
    if (-not $paths.Contains('production.env')) { throw 'The staging manifest must include production.env.' }
    foreach ($path in $paths) {
        $prefix = $path
        while ($prefix.Contains('/')) {
            $prefix = $prefix.Substring(0, $prefix.LastIndexOf('/'))
            if ($paths.Contains($prefix)) { throw 'A staged file is also listed as a parent directory.' }
        }
    }
    return $parsed
}

function New-ProtectedSecurity([bool] $Directory) {
    $inheritance = [Security.AccessControl.InheritanceFlags]::None
    $security = [Security.AccessControl.FileSecurity]::new()
    if ($Directory) {
        $security = [Security.AccessControl.DirectorySecurity]::new()
        $inheritance = [Security.AccessControl.InheritanceFlags]::ContainerInherit -bor
            [Security.AccessControl.InheritanceFlags]::ObjectInherit
    }
    $security.SetOwner($admin)
    $security.SetAccessRuleProtection($true, $false)
    foreach ($identity in @($admin, $system, $reader)) {
        $rights = [Security.AccessControl.FileSystemRights]::FullControl
        if ($identity -eq $reader) { $rights = [Security.AccessControl.FileSystemRights]::ReadAndExecute }
        $rule = [Security.AccessControl.FileSystemAccessRule]::new(
            $identity, $rights, $inheritance, [Security.AccessControl.PropagationFlags]::None,
            [Security.AccessControl.AccessControlType]::Allow)
        $security.AddAccessRule($rule)
    }
    return $security
}

function Get-PathSecurity([string] $Path, [bool] $Directory) {
    $sections = [Security.AccessControl.AccessControlSections]::Owner -bor
        [Security.AccessControl.AccessControlSections]::Access
    if ($PSVersionTable.PSEdition -eq 'Desktop') {
        if ($Directory) { return [IO.Directory]::GetAccessControl($Path, $sections) }
        return [IO.File]::GetAccessControl($Path, $sections)
    }
    if ($Directory) {
        return [IO.FileSystemAclExtensions]::GetAccessControl([IO.DirectoryInfo]::new($Path), $sections)
    }
    return [IO.FileSystemAclExtensions]::GetAccessControl([IO.FileInfo]::new($Path), $sections)
}

function Assert-ProtectedAccess([string] $Path, $Expected) {
    $actual = Get-PathSecurity $Path ($Expected -is [Security.AccessControl.DirectorySecurity])
    $sidType = [Security.Principal.SecurityIdentifier]
    if (-not $actual.AreAccessRulesProtected -or $actual.GetOwner($sidType) -ne $admin) {
        throw 'Production configuration has an unexpected owner or inherited permissions.'
    }
    $expectedRules = @($Expected.GetAccessRules($true, $true, $sidType))
    $actualRules = @($actual.GetAccessRules($true, $true, $sidType))
    if ($actualRules.Count -ne $expectedRules.Count) { throw 'Unexpected production configuration ACL.' }
    foreach ($want in $expectedRules) {
        $found = @($actualRules | Where-Object {
            $_.IdentityReference -eq $want.IdentityReference -and $_.FileSystemRights -eq $want.FileSystemRights -and
            $_.InheritanceFlags -eq $want.InheritanceFlags -and $_.PropagationFlags -eq $want.PropagationFlags -and
            $_.AccessControlType -eq $want.AccessControlType -and -not $_.IsInherited
        })
        if ($found.Count -ne 1) { throw 'Unexpected production configuration ACL.' }
    }
}

function Assert-ProtectedParent([string] $Path) {
    $acl = Get-PathSecurity $Path $true
    $sidType = [Security.Principal.SecurityIdentifier]
    $trusted = @($admin.Value, $system.Value, 'S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464')
    $dangerous = [Security.AccessControl.FileSystemRights]::DeleteSubdirectoriesAndFiles -bor
        [Security.AccessControl.FileSystemRights]::Delete -bor
        [Security.AccessControl.FileSystemRights]::ChangePermissions -bor
        [Security.AccessControl.FileSystemRights]::TakeOwnership -bor 0x10000000
    if ($acl.GetOwner($sidType).Value -notin $trusted) { throw 'Unexpected production configuration parent owner.' }
    foreach ($rule in $acl.GetAccessRules($true, $true, $sidType)) {
        if ($rule.AccessControlType -eq [Security.AccessControl.AccessControlType]::Allow -and
                -not ($rule.PropagationFlags -band [Security.AccessControl.PropagationFlags]::InheritOnly) -and
                ($rule.FileSystemRights -band $dangerous) -and $rule.IdentityReference.Value -notin $trusted) {
            throw 'A production configuration parent grants unsafe replacement rights.'
        }
    }
}

function New-ProtectedDirectory([string] $Path, $Security) {
    if ($PSVersionTable.PSEdition -eq 'Desktop') {
        [void] [IO.Directory]::CreateDirectory($Path, $Security)
    } else {
        [void] [IO.FileSystemAclExtensions]::CreateDirectory($Security, $Path)
    }
}

function New-ProtectedFile([string] $Path, $Security) {
    $rights = [Security.AccessControl.FileSystemRights]::Read -bor [Security.AccessControl.FileSystemRights]::Write
    if ($PSVersionTable.PSEdition -eq 'Desktop') {
        return [IO.FileStream]::new($Path, [IO.FileMode]::CreateNew, $rights, [IO.FileShare]::None,
            65536, [IO.FileOptions]::None, $Security)
    }
    return [IO.FileSystemAclExtensions]::Create([IO.FileInfo]::new($Path), [IO.FileMode]::CreateNew,
        $rights, [IO.FileShare]::None, 65536, [IO.FileOptions]::None, $Security)
}

$stageHandles = [Collections.Generic.List[IDisposable]]::new()
$destHandles = [Collections.Generic.List[IDisposable]]::new()
$pending = $null
$pendingCreated = $false
try {
    if ($StageDirectory -notmatch '^[A-Za-z]:[\\/]') { throw 'StageDirectory must be an absolute local drive path.' }
    $stage = [IO.Path]::GetFullPath($StageDirectory).Replace('/', '\')
    Open-DirectoryChain $stage $stageHandles
    $manifestPath = [IO.Path]::Combine($stage, 'manifest.json')
    $manifestSource = Open-PhysicalFile $manifestPath
    try { $manifest = Read-Manifest $manifestSource } finally { $manifestSource.Dispose() }

    $root = 'C:\ProgramData\TradingBot-ProdConfig'
    $destination = [IO.Path]::Combine($root, $manifest.release_id)
    $directoryAcl = New-ProtectedSecurity $true
    $fileAcl = New-ProtectedSecurity $false
    if (-not $ValidateOnly) {
        Open-DirectoryChain ([IO.Path]::GetDirectoryName($root)) $destHandles
        Assert-ProtectedParent 'C:\'
        Assert-ProtectedParent 'C:\ProgramData'
        if ($handleApi::GetFileAttributesW($root) -eq [uint32]::MaxValue) {
            New-ProtectedDirectory $root $directoryAcl
        }
        $destHandles.Add((Open-PhysicalHandle $root $true))
        Assert-ProtectedAccess $root $directoryAcl
        if ($handleApi::GetFileAttributesW($destination) -ne [uint32]::MaxValue) {
            throw 'The production configuration release already exists.'
        }
        $pending = [IO.Path]::Combine($root, 'pending-' + [Guid]::NewGuid().ToString('N'))
        New-ProtectedDirectory $pending $directoryAcl
        Assert-ProtectedAccess $pending $directoryAcl
        $pendingCreated = $true
    }

    foreach ($entry in $manifest.files) {
        $relative = $entry.relative_path.Replace('/', '\')
        $sourcePath = [IO.Path]::Combine($stage, $relative)
        $childHandles = [Collections.Generic.List[IDisposable]]::new()
        try {
            $sourceParent = [IO.Path]::GetDirectoryName($sourcePath)
            $cursor = $stage
            $nested = $sourceParent.Substring($stage.TrimEnd('\').Length).TrimStart('\')
            if ($nested) {
                foreach ($part in $nested.Split('\')) {
                    $cursor = [IO.Path]::Combine($cursor, $part)
                    $childHandles.Add((Open-PhysicalHandle $cursor $true))
                }
            }
            $source = Open-PhysicalFile $sourcePath
            try {
                if ((Get-StreamSha256 $source) -cne $entry.sha256) { throw 'A staged file SHA-256 did not match.' }
                if ($ValidateOnly) { continue }
                $cursor = $pending
                if ($nested) {
                    foreach ($part in $nested.Split('\')) {
                        $cursor = [IO.Path]::Combine($cursor, $part)
                        if ($handleApi::GetFileAttributesW($cursor) -eq [uint32]::MaxValue) {
                            New-ProtectedDirectory $cursor $directoryAcl
                        }
                        Assert-ProtectedAccess $cursor $directoryAcl
                    }
                }
                $target = [IO.Path]::Combine($pending, $relative)
                $copy = New-ProtectedFile $target $fileAcl
                try {
                    $source.Position = 0
                    $source.CopyTo($copy)
                    $copy.Flush($true)
                    if ((Get-StreamSha256 $copy) -cne $entry.sha256) { throw 'A copied file SHA-256 did not match.' }
                } finally { $copy.Dispose() }
                Assert-ProtectedAccess $target $fileAcl
            } finally { $source.Dispose() }
        } finally {
            for ($i = $childHandles.Count - 1; $i -ge 0; $i--) { $childHandles[$i].Dispose() }
        }
    }
    if (-not $ValidateOnly) {
        [IO.Directory]::Move($pending, $destination)
        $pendingCreated = $false
        Assert-ProtectedAccess $destination $directoryAcl
    }
    [pscustomobject]@{
        installed = -not $ValidateOnly
        release_id = $manifest.release_id
        file_count = $manifest.files.Count
        env_file = [IO.Path]::Combine($destination, 'production.env')
    } | ConvertTo-Json -Compress
} catch {
    # Do not let PowerShell print the source or destination paths or JSON bytes.
    if ($_.Exception.GetType() -eq [System.Management.Automation.RuntimeException]) { throw }
    throw 'Production configuration provisioning failed.'
} finally {
    if ($pendingCreated -and $pending -and [IO.Directory]::Exists($pending)) {
        $resolved = [IO.Path]::GetFullPath($pending)
        if ($resolved -ceq $pending -and [IO.Path]::GetDirectoryName($resolved) -ceq $root -and
                [IO.Path]::GetFileName($resolved) -cmatch '^pending-[0-9a-f]{32}$') {
            (Open-PhysicalHandle $resolved $true).Dispose()
            [IO.Directory]::Delete($resolved, $true)
        }
    }
    for ($i = $destHandles.Count - 1; $i -ge 0; $i--) { $destHandles[$i].Dispose() }
    for ($i = $stageHandles.Count - 1; $i -ge 0; $i--) { $stageHandles[$i].Dispose() }
}
