#requires -Version 5.1

[CmdletBinding(DefaultParameterSetName = 'Prepare')]
param(
    [Parameter(Mandatory, ParameterSetName = 'Check')]
    [switch] $Check,

    [ValidatePattern('^[A-Za-z][A-Za-z0-9._-]{0,19}$')]
    [string] $SignerAccount = 'TradingBotSigner',

    [Parameter(Mandatory, ParameterSetName = 'Prepare')]
    [string] $ExecutorSid,

    [Parameter(Mandatory, ParameterSetName = 'Prepare')]
    [string] $SignerBinary,

    [Parameter(Mandatory, ParameterSetName = 'Prepare')]
    [ValidatePattern('^[a-fA-F0-9]{64}$')]
    [string] $ExpectedBinarySha256,

    [Parameter(ParameterSetName = 'Prepare')]
    [switch] $CreateSignerAccount,

    [Parameter(ParameterSetName = 'Prepare')]
    [switch] $InitializeBudget
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT -or -not [Environment]::Is64BitProcess) {
    throw 'The local signer initializer requires Windows.'
}

$administratorsSid = [Security.Principal.SecurityIdentifier]::new('S-1-5-32-544')
$systemSid = [Security.Principal.SecurityIdentifier]::new('S-1-5-18')
$principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
$elevated = $principal.IsInRole($administratorsSid)
$root = Join-Path ([Environment]::GetFolderPath('CommonApplicationData')) 'TradingBot-LocalSigner'
$vault = Join-Path $root 'vault'
$publicPath = Join-Path $vault 'signer_public.json'
$keyPaths = @('wallet.dpapi', 'approval.dpapi', 'ssh_host.dpapi') | ForEach-Object { Join-Path $vault $_ }

if ($Check) {
    $account = Get-LocalUser -Name $SignerAccount -ErrorAction SilentlyContinue
    [pscustomobject]@{
        administrator = $elevated
        signer_account_exists = $null -ne $account
        vault_metadata_exists = Test-Path -LiteralPath $publicPath -PathType Leaf -ErrorAction SilentlyContinue
    }
    return
}

if (-not $elevated) {
    throw 'Start an administrator PowerShell to provision the independent Windows signing account and vault.'
}

function Get-PlainItem([string] $Path, [switch] $Directory) {
    $item = Get-Item -LiteralPath $Path -Force
    if ($Directory.IsPresent -ne ($item -is [IO.DirectoryInfo])) {
        throw 'Expected a regular filesystem item.'
    }
    $ancestor = if ($Directory) { $item } else { $item.Directory }
    if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
        throw 'Signer provisioning requires physical paths.'
    }
    while ($null -ne $ancestor) {
        if ($ancestor.Attributes -band [IO.FileAttributes]::ReparsePoint) {
            throw 'Signer provisioning requires physical paths.'
        }
        $ancestor = $ancestor.Parent
    }
    return $item
}

function Get-SignerCredential([string] $QualifiedName) {
    $credential = Get-Credential -UserName $QualifiedName -Message 'Enter the dedicated local TradingBot signer account password.'
    if ($null -eq $credential -or $credential.UserName -ine $QualifiedName -or $credential.Password.Length -eq 0) {
        throw 'Credentials for the exact dedicated local signer account are required.'
    }
    return $credential
}

function Set-PrivateDirectory([string] $Path, [Security.Principal.SecurityIdentifier] $SignerSid,
        [Security.AccessControl.FileSystemRights] $SignerRights) {
    $fullControl = [Security.AccessControl.FileSystemRights]::FullControl
    $inherit = [Security.AccessControl.InheritanceFlags]'ContainerInherit, ObjectInherit'
    $noPropagation = [Security.AccessControl.PropagationFlags]::None
    $expectedAcl = [Security.AccessControl.DirectorySecurity]::new()
    $expectedAcl.SetOwner($administratorsSid)
    $expectedAcl.SetAccessRuleProtection($true, $false)
    foreach ($entry in @(@($administratorsSid, $fullControl), @($systemSid, $fullControl), @($SignerSid, $SignerRights))) {
        $rule = [Security.AccessControl.FileSystemAccessRule]::new($entry[0], $entry[1], $inherit, $noPropagation, 'Allow')
        $expectedAcl.AddAccessRule($rule)
    }
    if (-not (Test-Path -LiteralPath $Path)) {
        if ($PSVersionTable.PSEdition -eq 'Desktop') {
            [IO.Directory]::CreateDirectory($Path, $expectedAcl) | Out-Null
        } else {
            [IO.FileSystemAclExtensions]::CreateDirectory($expectedAcl, $Path) | Out-Null
        }
    }
    $directory = Get-PlainItem -Path $Path -Directory
    $sections = [Security.AccessControl.AccessControlSections]'Owner, Access'
    $actualAcl = if ($PSVersionTable.PSEdition -eq 'Desktop') {
        $directory.GetAccessControl($sections)
    } else {
        [IO.FileSystemAclExtensions]::GetAccessControl($directory, $sections)
    }
    $expectedRules = @($expectedAcl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier]))
    $actualRules = @($actualAcl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier]))
    if (-not $actualAcl.AreAccessRulesProtected -or $actualAcl.GetOwner([Security.Principal.SecurityIdentifier]) -ne $administratorsSid -or
            $actualRules.Count -ne $expectedRules.Count) {
        throw 'An existing signer directory has an unexpected owner or ACL.'
    }
    foreach ($expected in $expectedRules) {
        $match = @($actualRules | Where-Object {
            $_.IdentityReference -eq $expected.IdentityReference -and $_.FileSystemRights -eq $expected.FileSystemRights -and
            $_.InheritanceFlags -eq $expected.InheritanceFlags -and $_.PropagationFlags -eq $expected.PropagationFlags -and
            $_.AccessControlType -eq $expected.AccessControlType -and -not $_.IsInherited
        })
        if ($match.Count -ne 1) {
            throw 'An existing signer directory has an unexpected ACL entry.'
        }
    }
}

function Read-PublicMetadata([string] $SignerSid) {
    # Read directory entries. The encrypted files grant access only to the
    # signer, so the operator does not open them even for an attribute check.
    $files = @(Get-ChildItem -LiteralPath $vault -Force -File)
    foreach ($path in @($publicPath) + $keyPaths) {
        $name = Split-Path -Leaf $path
        $matches = @($files | Where-Object Name -ceq $name)
        if ($matches.Count -ne 1 -or ($matches[0].Attributes -band [IO.FileAttributes]::ReparsePoint) -or
                $matches[0].Length -lt 1 -or $matches[0].Length -gt 16384) {
            throw 'Signer initialization did not produce the expected set of files.'
        }
    }
    $metadata = Get-Content -LiteralPath $publicPath -Encoding utf8 -Raw | ConvertFrom-Json
    if ($metadata.schema_version -cne '1' -or $metadata.operator_windows_sid -cne $SignerSid -or
            $metadata.wallet -cnotmatch '^[1-9A-HJ-NP-Za-km-z]{32,44}$' -or $metadata.approval_public_key -cnotmatch '^[A-Za-z0-9+/]{43}=$' -or
            $metadata.ssh_host_key -cnotmatch '^ssh-ed25519 [A-Za-z0-9+/=]+$') {
        throw 'Signer initialization did not produce valid public metadata.'
    }
    [pscustomobject]@{
        wallet = $metadata.wallet
        approval_public_key = $metadata.approval_public_key
        ssh_host_key = $metadata.ssh_host_key
        signer_windows_sid = $SignerSid
        public_metadata_path = $publicPath
    }
}

function Wait-ForInitialization([Diagnostics.Process] $Process, [int] $TimeoutMilliseconds = 90000) {
    $diagnostic = $Process.StandardError.ReadToEndAsync()
    if (-not $Process.WaitForExit($TimeoutMilliseconds)) {
        if (-not $Process.HasExited) { $Process.Kill() }
        throw 'The signer executable did not finish. Inspect the vault before retrying.'
    }
    $exitCode = $Process.ExitCode
    if ($exitCode -eq 0) { return }
    $detail = if ($diagnostic.Wait(2000)) { $diagnostic.Result.Trim() } else { '' }
    if ($detail.Length -gt 500) { $detail = $detail.Substring(0, 500) }
    if ($detail) {
        throw ('Signer executable exited with code {0}. {1}' -f $exitCode, $detail)
    }
    throw ('Signer executable exited with code {0}.' -f $exitCode)
}

$executor = [Security.Principal.SecurityIdentifier]::new($ExecutorSid)
if ($executor.Value -cne $ExecutorSid -or $null -eq (Get-LocalUser -SID $executor -ErrorAction SilentlyContinue)) {
    throw 'Executor SID must identify a local Windows user.'
}
if ($SignerBinary -cnotmatch '^[A-Za-z]:[\\/]' -or $SignerBinary.Contains('"')) {
    throw 'Provide an absolute path to the reviewed jupiter-signer.exe.'
}
$source = Get-PlainItem $SignerBinary
if ($source.Name -ine 'jupiter-signer.exe' -or (Get-FileHash -LiteralPath $source.FullName -Algorithm SHA256).Hash -ine $ExpectedBinarySha256) {
    throw 'The signer executable does not match the reviewed release.'
}
for ($parent = Get-PlainItem (Split-Path -Parent $root) -Directory; $null -ne $parent; $parent = $parent.Parent) {
    if (Test-Path -LiteralPath (Join-Path $parent.FullName '.git')) {
        throw 'Signer storage must be outside Git.'
    }
}
$qualified = "$env:COMPUTERNAME\$SignerAccount"
$credential = $null
$signer = Get-LocalUser -Name $SignerAccount -ErrorAction SilentlyContinue
if ($null -eq $signer) {
    if (-not $CreateSignerAccount) {
        throw 'Create the dedicated local signer account with -CreateSignerAccount, or select an existing dedicated standard account.'
    }
    $credential = Get-SignerCredential $qualified
    $signer = New-LocalUser -Name $SignerAccount -Password $credential.Password -Description 'Dedicated TradingBot signing identity'
}
if (-not $signer.Enabled -or $signer.SID -eq $executor -or ($signer.SID.Value -match '-(500|501|503|504)$')) {
    throw 'The signer must be an enabled, separate, dedicated local account.'
}
$isAdministrator = @(Get-LocalGroupMember -SID $administratorsSid | Where-Object { $_.SID -eq $signer.SID }).Count -gt 0
if ($isAdministrator) {
    throw 'The dedicated signer must be a standard account.'
}

Set-PrivateDirectory $root $signer.SID 'ReadAndExecute'
$lockPath = Join-Path $root 'provision.lock'
if (Test-Path -LiteralPath $lockPath) {
    $null = Get-PlainItem $lockPath
}
$lock = [IO.File]::Open($lockPath, 'OpenOrCreate', 'ReadWrite', 'None')
try {
    Set-PrivateDirectory $vault $signer.SID 'Modify'
    $installed = Join-Path $root 'jupiter-signer.exe'
    if (-not (Test-Path -LiteralPath $installed)) {
        [IO.File]::Copy($source.FullName, $installed, $false)
    }
    $installedFile = Get-PlainItem $installed
    if ((Get-FileHash -LiteralPath $installedFile.FullName -Algorithm SHA256).Hash -ine $ExpectedBinarySha256) {
        throw 'The installed signer executable differs from the reviewed build.'
    }
    $initializationCommand = '--init-local-vault'
    if (Test-Path -LiteralPath $publicPath) {
        $metadata = Read-PublicMetadata $signer.SID.Value
        if (-not $InitializeBudget) {
            $metadata
            return
        }
        $initializationCommand = '--init-local-budget'
    } else {
        $keyNames = @($keyPaths | ForEach-Object { Split-Path -Leaf $_ })
        if (@(Get-ChildItem -LiteralPath $vault -Force | Where-Object { $_.Name -in $keyNames }).Count -gt 0) {
            throw 'Existing signer keys are missing their public metadata. Inspect the vault before retrying.'
        }
    }
    if ($null -eq $credential) {
        $credential = Get-SignerCredential $qualified
    }

    # Load the signer's own Windows profile explicitly. The executable creates
    # DPAPI keys under that account, and the installer waits on its process
    # handle instead of inferring completion from Task Scheduler timestamps.
    $start = [Diagnostics.ProcessStartInfo]::new()
    $start.FileName = $installed
    $start.Arguments = '{0} "{1}" "{2}" "{3}"' -f $initializationCommand, $vault, $signer.SID.Value, $ExecutorSid
    $start.WorkingDirectory = $root
    $start.UseShellExecute = $false
    $start.CreateNoWindow = $true
    $start.RedirectStandardError = $true
    $start.LoadUserProfile = $true
    $start.Domain = $env:COMPUTERNAME
    $start.UserName = $SignerAccount
    $start.Password = $credential.Password
    try {
        $process = [Diagnostics.Process]::Start($start)
    } catch {
        $cause = $_.Exception.GetBaseException()
        if ($cause -is [ComponentModel.Win32Exception]) {
            throw ('Windows could not start the signer as {0}. Win32 error {1}: {2}' -f $SignerAccount, $cause.NativeErrorCode, $cause.Message)
        }
        throw ('Windows could not start the signer as {0}. {1}' -f $SignerAccount, $cause.Message)
    } finally {
        $start.Password = $null
        $credential = $null
    }
    if ($null -eq $process) { throw 'Windows did not return a handle for the signer executable.' }
    try { Wait-ForInitialization $process } finally { $process.Dispose() }
    Read-PublicMetadata $signer.SID.Value
} finally {
    $lock.Dispose()
}
