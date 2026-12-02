#requires -Version 7.0
[CmdletBinding(DefaultParameterSetName = 'Verify')]
param(
    [Parameter(Mandatory)]
    [string] $ReleaseDirectory,

    [Parameter(Mandatory)]
    [ValidatePattern('^[0-9a-fA-F]{64}$')]
    [string] $ExpectedManifestSha256,

    [Parameter(Mandatory, ParameterSetName = 'Preflight')]
    [switch] $Preflight,

    [Parameter(Mandatory, ParameterSetName = 'Preflight')]
    [Parameter(Mandatory, ParameterSetName = 'InspectBuildRoute')]
    [ValidatePattern('^[1-9A-HJ-NP-Za-km-z]{32,44}$')]
    [string] $Wallet,

    [Parameter(Mandatory, ParameterSetName = 'CheckManualBuild')]
    [switch] $CheckManualBuild,

    [Parameter(Mandatory, ParameterSetName = 'InspectBuildRoute')]
    [switch] $InspectBuildRoute,

    [Parameter(Mandatory, ParameterSetName = 'InspectBuildRoute')]
    [ValidateSet('BUY', 'SELL')]
    [string] $Side,

    [Parameter(Mandatory, ParameterSetName = 'InspectBuildRoute')]
    [ValidatePattern('^[1-9][0-9]{0,19}$')]
    [string] $RawAmount,

    [Parameter(Mandatory, ParameterSetName = 'ProbeManualBuild')]
    [switch] $ProbeManualBuild,

    [Parameter(Mandatory, ParameterSetName = 'ManualBuild')]
    [switch] $ManualBuild,

    [Parameter(Mandatory, ParameterSetName = 'CheckManualBuild')]
    [Parameter(Mandatory, ParameterSetName = 'InspectBuildRoute')]
    [Parameter(Mandatory, ParameterSetName = 'ProbeManualBuild')]
    [Parameter(Mandatory, ParameterSetName = 'ManualBuild')]
    [string] $SettingsFile
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

if (-not $IsWindows) {
    throw 'This verifier is for the Windows Phantom release.'
}

function Get-PlainOperatorFile([string] $Path, [long] $MaxBytes) {
    try {
        $pathName = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Path)
        if ($pathName -notmatch '^[A-Za-z]:[\\/]') {
            throw 'not a local path'
        }
        $item = Get-Item -LiteralPath $pathName -Force
    } catch {
        throw 'An operation settings or public input file cannot be opened.'
    }
    if ($item -isnot [IO.FileInfo] -or $item.Length -gt $MaxBytes -or
        ($item.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw 'Operation settings and public inputs must be bounded regular files.'
    }
    for ($parent = $item.Directory; $null -ne $parent; $parent = $parent.Parent) {
        if (($parent.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
            (Test-Path -LiteralPath (Join-Path $parent.FullName '.git'))) {
            throw 'Use an operation settings directory outside Git with ordinary directories along its path.'
        }
    }
    return $item
}

function Test-NestedPath([string] $ParentPath, [string] $ChildPath) {
    $relative = [IO.Path]::GetRelativePath($ParentPath, $ChildPath)
    return -not [IO.Path]::IsPathRooted($relative) -and $relative -ne '..' -and
        -not $relative.StartsWith('..' + [IO.Path]::DirectorySeparatorChar, [StringComparison]::Ordinal)
}

function Resolve-PublicOperationInput([string] $OperationDirectory, [string] $Path, [long] $MaxBytes) {
    try {
        $fullPath = [IO.Path]::GetFullPath($Path, $OperationDirectory)
    } catch {
        throw 'A public operation input has an invalid path.'
    }
    if (-not (Test-NestedPath $OperationDirectory $fullPath)) {
        throw 'Public operation inputs must be stored in the separate operation settings directory.'
    }
    return (Get-PlainOperatorFile $fullPath $MaxBytes).FullName
}

function Read-ValidatedOperationSettings([string] $Path, [string] $ReleasePath, [bool] $InspectOnly) {
    $file = Get-PlainOperatorFile $Path 16384
    if (Test-NestedPath $ReleasePath $file.Directory.FullName) {
        throw 'Keep operation settings outside the release directory.'
    }
    $common = @('TRADINGBOT_JUPITER_API_KEY', 'TRADINGBOT_SOLANA_RPC_URL')
    $additional = @(
        'TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL'
        'TRADINGBOT_JUPITER_SUBMISSION_DATABASE_URL'
        'TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY'
        'TRADINGBOT_JUPITER_APPROVAL_SEED_B64'
        'TRADINGBOT_JUPITER_OWNER_POLICY_PATH'
        'TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY'
        'TRADINGBOT_JUPITER_OWNER_POLICY_SIGNATURE_B64'
        'TRADINGBOT_JUPITER_PHANTOM_CONFIG_PATH'
    )
    $allowed = $common + $additional
    $settings = [Collections.Generic.Dictionary[string,string]]::new([StringComparer]::Ordinal)
    try {
        $lines = [IO.File]::ReadAllLines($file.FullName, [Text.UTF8Encoding]::new($false, $true))
    } catch {
        throw 'Operation settings are not readable UTF-8.'
    }
    foreach ($line in $lines) {
        if (!$line.Trim() -or $line.TrimStart().StartsWith('#')) { continue }
        if ($line -cnotmatch '^([A-Z][A-Z0-9_]*)=(.*)$' -or $Matches[1] -cnotin $allowed) {
            throw 'Operation settings contain an unknown assignment.'
        }
        $name = $Matches[1]
        $value = $Matches[2]
        if ($value -ne $value.Trim() -or $value -match '[\x00-\x1f\x7f]' -or !$settings.TryAdd($name, $value)) {
            throw 'Operation settings contain a duplicate or malformed assignment.'
        }
    }

    $required = if ($InspectOnly) { $common } else { $allowed }
    $missing = @($required | Where-Object { !$settings.ContainsKey($_) -or !$settings[$_] })
    if ($missing.Count -ne 0) {
        throw "Missing operation settings: $($missing -join ', ')."
    }
    $rpc = $null
    if (![uri]::TryCreate($settings['TRADINGBOT_SOLANA_RPC_URL'], 'Absolute', [ref]$rpc) -or
        $rpc.Scheme -cne 'https' -or !$rpc.Host -or $rpc.UserInfo -or $rpc.Fragment) {
        throw 'The operation RPC URL must use HTTPS and have no user info or fragment.'
    }
    if ($settings['TRADINGBOT_JUPITER_API_KEY'] -cnotmatch '^[!-~]{1,512}$') {
        throw 'The Jupiter API key setting has invalid syntax.'
    }
    if ($InspectOnly) {
        return @{
            TRADINGBOT_JUPITER_API_KEY = $settings['TRADINGBOT_JUPITER_API_KEY']
            TRADINGBOT_SOLANA_RPC_URL = $settings['TRADINGBOT_SOLANA_RPC_URL']
        }
    }

    $dbNames = foreach ($name in $additional[0..1]) {
        $dsn = $null
        if (![uri]::TryCreate($settings[$name], 'Absolute', [ref]$dsn) -or
            $dsn.Scheme -cnotin @('postgres', 'postgresql') -or !$dsn.Host -or $dsn.Fragment -or
            $dsn.AbsolutePath -cnotmatch '^/[A-Za-z0-9_][A-Za-z0-9_-]{0,62}$') {
            throw 'Each PostgreSQL setting must name its dedicated database in a full connection URL.'
        }
        if ($dsn.Query) {
            $seenOptions = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
            foreach ($option in $dsn.Query.Substring(1).Split('&')) {
                $optionName = [uri]::UnescapeDataString(($option -split '=', 2)[0])
                if ($optionName -cnotin @('sslmode', 'sslrootcert', 'sslcert', 'sslkey', 'connect_timeout') -or
                    !$seenOptions.Add($optionName)) {
                    throw 'A PostgreSQL URL has an unsupported or duplicate connection option.'
                }
            }
        }
        $dsn.AbsolutePath
    }
    if ($dbNames[0] -eq $dbNames[1]) {
        throw 'Reservation and submission must name different live databases.'
    }

    foreach ($name in @('TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY', 'TRADINGBOT_JUPITER_APPROVAL_SEED_B64',
            'TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY', 'TRADINGBOT_JUPITER_OWNER_POLICY_SIGNATURE_B64')) {
        $bytes = $null
        try {
            $bytes = [Convert]::FromBase64String($settings[$name])
            $length = if ($name.EndsWith('SIGNATURE_B64')) { 64 } else { 32 }
            if ($bytes.Length -ne $length -or [Convert]::ToBase64String($bytes) -cne $settings[$name]) {
                throw 'wrong encoding'
            }
        } catch {
            throw "Operation key or signature has invalid encoding: $name."
        } finally {
            if ($null -ne $bytes) { [Array]::Clear($bytes) }
        }
    }
    if ($settings['TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY'] -ceq $settings['TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY']) {
        throw 'Use separate owner-policy and executor approval keys.'
    }
    $operationDirectory = $file.Directory.FullName
    $policyName = 'TRADINGBOT_JUPITER_OWNER_POLICY_PATH'
    $routeName = 'TRADINGBOT_JUPITER_PHANTOM_CONFIG_PATH'
    $settings[$policyName] = Resolve-PublicOperationInput $operationDirectory $settings[$policyName] 16384
    $settings[$routeName] = Resolve-PublicOperationInput $operationDirectory $settings[$routeName] 32768
    try {
        $policy = [IO.File]::ReadAllText($settings[$policyName]) | ConvertFrom-Json -AsHashtable -Depth 16
        $routes = [IO.File]::ReadAllText($settings[$routeName]) | ConvertFrom-Json -AsHashtable -Depth 16
        if ($policy -isnot [System.Collections.IDictionary] -or $routes -isnot [System.Collections.IDictionary] -or
            $policy['owner'] -cnotmatch '^[1-9A-HJ-NP-Za-km-z]{32,44}$' -or
            $policy['owner'] -cne $routes['ids']['owner'] -or @($policy['routes']).Count -lt 2) {
            throw 'invalid policy or owner'
        }
        foreach ($route in @($routes['buy_route'], $routes['sell_route'])) {
            if ($route['owner'] -cne $policy['owner'] -or $route['execution_transport'] -cne 'solana_rpc' -or
                $route['nvdax_clmm']['route_instruction_format'] -cne 'route_v2') {
                throw 'invalid route'
            }
        }
    } catch {
        throw 'Public settings must bind both RouteV2 RPC directions to the owner in the detached policy.'
    }
    return ,$settings
}

$release = Get-Item -LiteralPath $ReleaseDirectory -Force
if ($release -isnot [IO.DirectoryInfo]) {
    throw 'ReleaseDirectory must be an existing directory.'
}
for ($directory = $release; $null -ne $directory; $directory = $directory.Parent) {
    if (($directory.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
        (Test-Path -LiteralPath (Join-Path $directory.FullName '.git'))) {
        throw 'Use a release directory outside Git with ordinary directories along its path.'
    }
}

$manifestPath = Get-Item -LiteralPath (Join-Path $release.FullName 'release.json') -Force
$binaryPath = Get-Item -LiteralPath (Join-Path $release.FullName 'jupiter-phantom.exe') -Force
foreach ($file in @($manifestPath, $binaryPath)) {
    if ($file -isnot [IO.FileInfo] -or ($file.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw 'The release manifest and executable must be regular files.'
    }
}

$manifestStream = $null
$binaryStream = $null
try {
    $manifestStream = [IO.File]::Open($manifestPath.FullName, 'Open', 'Read', 'Read')
    if ($manifestStream.Length -lt 2 -or $manifestStream.Length -gt 16384) {
        throw 'Release manifest size is invalid.'
    }
    $manifestHash = [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData($manifestStream)).ToLowerInvariant()
    if ($manifestHash -cne $ExpectedManifestSha256.ToLowerInvariant()) {
        throw 'Release manifest does not match the independently approved SHA-256.'
    }
    $manifestStream.Position = 0
    $reader = [IO.StreamReader]::new($manifestStream, [Text.UTF8Encoding]::new($false, $true), $false, 1024, $true)
    try {
        $manifest = $reader.ReadToEnd() | ConvertFrom-Json -AsHashtable -Depth 8
    } finally {
        $reader.Dispose()
    }
    $architecture = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
    $goArchitecture = @{x64 = 'amd64'; arm64 = 'arm64'; x86 = '386'}[$architecture]
    $requiredChecks = @(
        'go mod verify'
        'go vet -mod=readonly ./...'
        'go test -mod=readonly -count=1 ./...'
        'go build -mod=readonly -trimpath -buildvcs=false ./cmd/jupiter-phantom'
    )
    if ($manifest -isnot [System.Collections.IDictionary] -or $manifest.Count -ne 7 -or
        $manifest['schema_version'] -cne '1.0' -or $manifest['component'] -cne 'jupiter-phantom' -or
        $manifest['source_commit'] -cnotmatch '^(?:[0-9a-f]{40}|[0-9a-f]{64})$' -or
        -not $goArchitecture -or $manifest['platform'] -cne "windows/$goArchitecture" -or
        $manifest['go_version'] -cnotmatch '^go[0-9]+\.[0-9]+\.[0-9]+$' -or
        $manifest['binary'] -isnot [System.Collections.IDictionary] -or $manifest['binary'].Count -ne 2 -or
        $manifest['binary']['file'] -cne 'jupiter-phantom.exe' -or
        $manifest['binary']['sha256'] -cnotmatch '^[0-9a-f]{64}$' -or
        $manifest['checks'] -isnot [array] -or $manifest['checks'].Count -ne $requiredChecks.Count -or
        ($manifest['checks'] -join '`n') -cne ($requiredChecks -join '`n')) {
        throw 'Release manifest has invalid metadata, platform, or offline checks.'
    }

    # Keep read handles open through process execution so the verified files
    # cannot be replaced by an ordinary writer between verification and launch.
    $binaryStream = [IO.File]::Open($binaryPath.FullName, 'Open', 'Read', 'Read')
    $binaryHash = [Convert]::ToHexString([Security.Cryptography.SHA256]::HashData($binaryStream)).ToLowerInvariant()
    if ($binaryHash -cne $manifest['binary']['sha256']) {
        throw 'Release executable does not match the approved manifest.'
    }
    Write-Output "Verified Phantom release $($manifest['source_commit']) ($($manifest['platform']))."
    $arguments = @()
    $publicWallet = ''
    $processSettings = @{}
    if ($Preflight) {
        $arguments = @('--preflight')
        $publicWallet = $Wallet
    } elseif ($PSCmdlet.ParameterSetName -ne 'Verify') {
        if (Test-Path -LiteralPath (Join-Path $release.FullName '.env')) {
            throw 'The release directory must not contain a .env file.'
        }
        $processSettings = Read-ValidatedOperationSettings $SettingsFile $release.FullName ($InspectBuildRoute.IsPresent)
        if ($CheckManualBuild) {
            Write-Output 'Local manual-build settings have the required format. Signature, chain, market and database readiness are not verified.'
        } elseif ($InspectBuildRoute) {
            $amount = [uint64]0
            if (![uint64]::TryParse($RawAmount, [ref]$amount)) {
                throw 'RawAmount must fit in an unsigned 64-bit integer.'
            }
            $arguments = @('--inspect-build-route', $Side.ToUpperInvariant(), $RawAmount)
            $publicWallet = $Wallet
        } elseif ($ProbeManualBuild) {
            $arguments = @('--check-manual-build')
        } elseif ($ManualBuild) {
            $arguments = @('--manual-build')
        }
    }
    if ($arguments.Count -gt 0) {
        $start = [Diagnostics.ProcessStartInfo]::new($binaryPath.FullName)
        $start.UseShellExecute = $false
        $start.WorkingDirectory = $release.FullName
        foreach ($argument in $arguments) { $start.ArgumentList.Add($argument) }
        $start.Environment.Clear()
        $start.Environment['SystemRoot'] = [Environment]::GetFolderPath([Environment+SpecialFolder]::Windows)
        foreach ($key in $processSettings.Keys) { $start.Environment[$key] = $processSettings[$key] }
        if ($publicWallet) { $start.Environment['TRADINGBOT_JUPITER_WALLET'] = $publicWallet }
        $process = [Diagnostics.Process]::Start($start)
        try {
            $process.WaitForExit()
            if ($process.ExitCode -ne 0) {
                throw 'The verified Phantom command exited with an error.'
            }
        } finally {
            $process.Dispose()
        }
    }
} finally {
    if ($null -ne $binaryStream) { $binaryStream.Dispose() }
    if ($null -ne $manifestStream) { $manifestStream.Dispose() }
}
