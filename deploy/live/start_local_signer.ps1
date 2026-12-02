#requires -Version 5.1

[CmdletBinding(DefaultParameterSetName = 'Inspect')]
param(
    [Parameter(Mandatory)]
    [ValidatePattern('^[a-fA-F0-9]{64}$')]
    [string] $ExpectedBinarySha256,

    [Parameter(Mandatory)]
    [ValidatePattern('^[1-9A-HJ-NP-Za-km-z]{32,44}$')]
    [string] $ExpectedWalletAddress,

    [Parameter(Mandatory)]
    [string] $ExpectedOwnerAuthorityBase64,

    [Parameter(Mandatory)]
    [ValidatePattern('^S-1-(?:[0-9]+-){1,14}[0-9]+$')]
    [string] $ExecutorSid,

    [Parameter(Mandatory, ParameterSetName = 'Manual')]
    [switch] $Start,

    [Parameter(Mandatory, ParameterSetName = 'Register')]
    [switch] $RegisterStartup,

    [Parameter(Mandatory, ParameterSetName = 'Register')]
    [ValidatePattern('^[a-fA-F0-9]{64}$')]
    [string] $ExpectedLauncherSha256,

    [Parameter(Mandatory, ParameterSetName = 'Scheduled')]
    [switch] $RunScheduled
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'
if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT -or -not [Environment]::Is64BitProcess) {
    throw 'The local signer launcher requires 64-bit Windows PowerShell or PowerShell on Windows.'
}

$administratorsSid = [Security.Principal.SecurityIdentifier]::new('S-1-5-32-544')
$systemSid = [Security.Principal.SecurityIdentifier]::new('S-1-5-18')
$identity = [Security.Principal.WindowsIdentity]::GetCurrent()
$principal = [Security.Principal.WindowsPrincipal]::new($identity)
$signerName = 'TradingBotSigner'
$qualified = "$env:COMPUTERNAME\$signerName"
if ($RunScheduled) {
    if ($identity.Name -ine $qualified -or $principal.IsInRole($administratorsSid) -or $identity.User.Value -eq $ExecutorSid) {
        throw 'The scheduled signer must use its dedicated standard Windows account.'
    }
    $signerSid = $identity.User.Value
} else {
    if (-not $principal.IsInRole($administratorsSid)) {
        throw 'An administrator PowerShell is required to inspect the protected signer installation.'
    }
    $signer = Get-LocalUser -Name $signerName
    $executor = Get-LocalUser -SID ([Security.Principal.SecurityIdentifier]::new($ExecutorSid))
    $adminMembers = @(Get-LocalGroupMember -SID $administratorsSid | ForEach-Object { $_.SID.Value })
    if (-not $signer.Enabled -or -not $executor.Enabled -or $signer.SID.Value -eq $ExecutorSid -or
            $executor.SID.Value -cne $ExecutorSid -or $signer.SID.Value -in $adminMembers) {
        throw 'The signer must be an enabled standard Windows account distinct from the executor file owner.'
    }
    $signerSid = $signer.SID.Value
}

$root = Join-Path ([Environment]::GetFolderPath('CommonApplicationData')) 'TradingBot-LocalSigner'
$vault = Join-Path $root 'vault'
$binary = Join-Path $root 'jupiter-signer.exe'
$configuration = Join-Path $root 'signer.env'
$signerPort = 18673
$bridgeOrigin = 'http://127.0.0.1:18674'

function Get-PhysicalItem([string] $Path, [switch] $Directory) {
    $item = Get-Item -LiteralPath $Path -Force
    if ($Directory.IsPresent -ne ($item -is [IO.DirectoryInfo])) {
        throw 'Expected a regular signer file or directory.'
    }
    $ancestor = if ($Directory) { $item } else { $item.Directory }
    if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) {
        throw 'Signer inputs must use physical paths.'
    }
    while ($null -ne $ancestor) {
        if ($ancestor.Attributes -band [IO.FileAttributes]::ReparsePoint) {
            throw 'Signer inputs must use physical paths.'
        }
        $ancestor = $ancestor.Parent
    }
    return $item
}

function Assert-ProtectedAccess([IO.FileSystemInfo] $Item, [switch] $SignerMayModify) {
    $acl = Get-Acl -LiteralPath $Item.FullName
    $admins = @($administratorsSid.Value, $systemSid.Value)
    $owners = if ($SignerMayModify) { $admins + $signerSid } else { $admins }
    if ($acl.GetOwner([Security.Principal.SecurityIdentifier]).Value -notin $owners) {
        throw 'A signer input has an untrusted owner.'
    }
    $allowed = [Security.AccessControl.FileSystemRights]'ReadAndExecute, Synchronize'
    if ($SignerMayModify) { $allowed = [Security.AccessControl.FileSystemRights]'Modify, Synchronize' }
    foreach ($rule in $acl.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier])) {
        if ($rule.AccessControlType -ne [Security.AccessControl.AccessControlType]::Allow) { continue }
        $identity = $rule.IdentityReference.Value
        if ($identity -in $admins) { continue }
        if ($identity -ne $signerSid -or ($rule.FileSystemRights -band (-bnot $allowed)) -ne 0) {
            throw 'A signer input grants access outside the protected signer boundary.'
        }
    }
}

function Test-CanonicalBase64([string] $Value, [int] $Length) {
    try { $decoded = [Convert]::FromBase64String($Value) } catch { return $false }
    return ($decoded.Length -eq $Length -and [Convert]::ToBase64String($decoded) -ceq $Value)
}

function Read-SignerEnvironment([IO.FileInfo] $File) {
    if ($File.Length -eq 0 -or $File.Length -gt 16384) { throw 'Invalid signer environment size.' }
    $allowed = @(
        'TRADINGBOT_JUPITER_LOCAL_SIGNER_SID', 'TRADINGBOT_JUPITER_LOCAL_EXECUTOR_SID',
        'TRADINGBOT_JUPITER_LOCAL_VAULT_DIR', 'TRADINGBOT_JUPITER_LOCAL_WALLET_ADDRESS',
        'TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY', 'TRADINGBOT_JUPITER_LOCAL_SSH_HOST_KEY',
        'TRADINGBOT_JUPITER_LOCAL_SSH_EXECUTOR_PUBLIC_KEY', 'TRADINGBOT_JUPITER_LOCAL_SIGNER_LISTEN',
        'TRADINGBOT_SOLANA_RPC_URL', 'TRADINGBOT_JUPITER_RESERVATION_URL', 'TRADINGBOT_JUPITER_RESERVATION_TOKEN',
        'TRADINGBOT_JUPITER_OWNER_POLICY_PATH', 'TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY',
        'TRADINGBOT_JUPITER_OWNER_POLICY_SIGNATURE_B64'
    )
    $result = @{}
    foreach ($line in [IO.File]::ReadAllLines($File.FullName, [Text.Encoding]::UTF8)) {
        if ($line -match '^\s*(#.*)?$') { continue }
        if ($line -cnotmatch '^([A-Z][A-Z0-9_]+)=([\x20-\x7e]+)$' -or
                $Matches[1] -cnotin $allowed -or $result.ContainsKey($Matches[1])) {
            throw 'Invalid, unexpected or duplicate signer environment entry.'
        }
        $result.Add($Matches[1], $Matches[2])
    }
    if ($result.Count -ne $allowed.Count) { throw 'The signer environment is incomplete.' }
    return $result
}

function Test-BridgeHealth {
    try {
        $request = [Net.HttpWebRequest]::Create($bridgeOrigin + '/healthz')
        $request.Proxy = $null
        $request.AllowAutoRedirect = $false
        $request.Timeout = 2000
        $response = $request.GetResponse()
        try { return [int]$response.StatusCode -eq 204 } finally { $response.Dispose() }
    } catch { return $false }
}

$rootItem = Get-PhysicalItem $root -Directory
if (-not (Get-Acl -LiteralPath $rootItem.FullName).AreAccessRulesProtected) {
    throw 'The signer installation directory must have protected permissions.'
}
Assert-ProtectedAccess $rootItem
Assert-ProtectedAccess (Get-PhysicalItem $vault -Directory) -SignerMayModify
$binaryFile = Get-PhysicalItem $binary
Assert-ProtectedAccess $binaryFile
if ((Get-FileHash -LiteralPath $binaryFile.FullName -Algorithm SHA256).Hash -ine $ExpectedBinarySha256) {
    throw 'The installed signer executable does not match the reviewed SHA-256.'
}

$envFile = Get-PhysicalItem $configuration
Assert-ProtectedAccess $envFile
$settings = Read-SignerEnvironment $envFile
$policyPath = $settings.TRADINGBOT_JUPITER_OWNER_POLICY_PATH
$policyName = [IO.Path]::GetFileName($policyPath)
if ($policyName -cnotmatch '^owner-policy(?:-([a-f0-9]{64}))?\.json$' -or
        $policyPath -ine (Join-Path $root $policyName)) {
    throw 'The owner policy must be a protected, local signer file.'
}
$policyFile = Get-PhysicalItem $policyPath
Assert-ProtectedAccess $policyFile
$metadataFile = Get-PhysicalItem (Join-Path $vault 'signer_public.json')
Assert-ProtectedAccess $metadataFile -SignerMayModify
foreach ($file in @($metadataFile, $policyFile)) {
    if ($file.Length -eq 0 -or $file.Length -gt 16384) { throw 'Invalid signer metadata or policy file size.' }
}

if ($policyName -cmatch '^owner-policy-([a-f0-9]{64})\.json$' -and
        (Get-FileHash -LiteralPath $policyFile.FullName -Algorithm SHA256).Hash -ine $Matches[1]) {
    throw 'The owner-policy file does not match the SHA-256 in its name.'
}
$metadata = Get-Content -LiteralPath $metadataFile.FullName -Raw -Encoding UTF8 | ConvertFrom-Json
$policy = Get-Content -LiteralPath $policyFile.FullName -Raw -Encoding UTF8 | ConvertFrom-Json
$expiry = [DateTimeOffset]::MinValue
if ($policy.schema_version -isnot [string] -or $policy.schema_version -cne '3' -or $policy.owner -cne $ExpectedWalletAddress -or
        -not $policy.PSObject.Properties['automation_budget'] -or $null -eq $policy.automation_budget -or
        $policy.allow_automation -isnot [bool] -or -not $policy.allow_automation -or
        -not [DateTimeOffset]::TryParse([string]$policy.expires_at, [ref]$expiry) -or $expiry -le [DateTimeOffset]::UtcNow -or
        -not (Test-CanonicalBase64 $ExpectedOwnerAuthorityBase64 32) -or
        $settings.TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY -cne $ExpectedOwnerAuthorityBase64 -or
        -not (Test-CanonicalBase64 $settings.TRADINGBOT_JUPITER_OWNER_POLICY_SIGNATURE_B64 64)) {
    throw 'The signer requires an unexpired v3 automation policy with a lifetime budget, a detached signature and the expected owner authority.'
}

if ($metadata.schema_version -isnot [string] -or $metadata.schema_version -cne '1' -or
        $metadata.operator_windows_sid -cne $signerSid -or
        $metadata.wallet -cne $ExpectedWalletAddress -or
        $settings.TRADINGBOT_JUPITER_LOCAL_SIGNER_SID -cne $signerSid -or
        $settings.TRADINGBOT_JUPITER_LOCAL_EXECUTOR_SID -cne $ExecutorSid -or
        $settings.TRADINGBOT_JUPITER_LOCAL_WALLET_ADDRESS -cne $ExpectedWalletAddress -or
        $settings.TRADINGBOT_JUPITER_LOCAL_VAULT_DIR -ine $vault -or
        $settings.TRADINGBOT_JUPITER_LOCAL_SIGNER_LISTEN -cne ('127.0.0.1:{0}' -f $signerPort) -or
        $settings.TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY -cne $metadata.approval_public_key -or
        $settings.TRADINGBOT_JUPITER_LOCAL_SSH_HOST_KEY -cne $metadata.ssh_host_key -or
        -not (Test-CanonicalBase64 $metadata.approval_public_key 32) -or
        $metadata.approval_public_key -ceq $ExpectedOwnerAuthorityBase64 -or
        $metadata.ssh_host_key -cnotmatch '^ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI[A-Za-z0-9+/]{43}$' -or
        $settings.TRADINGBOT_JUPITER_LOCAL_SSH_EXECUTOR_PUBLIC_KEY -cnotmatch '^ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAI[A-Za-z0-9+/]{43}$' -or
        $settings.TRADINGBOT_JUPITER_LOCAL_SSH_EXECUTOR_PUBLIC_KEY -ceq $metadata.ssh_host_key) {
    throw 'The local signer identity, vault, wallet or public keys do not match the protected configuration.'
}

$rpc = $null
$bridgeToken = $settings.TRADINGBOT_JUPITER_RESERVATION_TOKEN
if (-not [Uri]::TryCreate($settings.TRADINGBOT_SOLANA_RPC_URL, [UriKind]::Absolute, [ref]$rpc) -or
        $rpc.Scheme -cne 'https' -or -not $rpc.Host -or $rpc.UserInfo -or $rpc.Fragment -or
        $settings.TRADINGBOT_JUPITER_RESERVATION_URL -cne $bridgeOrigin -or
        $bridgeToken.Length -lt 32 -or $bridgeToken.Length -gt 256 -or $bridgeToken -cnotmatch '^[A-Za-z0-9._~+/-]+=*$') {
    throw 'A valid HTTPS RPC and the dedicated loopback reservation bridge configuration are required.'
}

function New-SignerProcessInfo {
    $info = [Diagnostics.ProcessStartInfo]::new()
    $info.FileName = $binaryFile.FullName
    $info.Arguments = '--serve-local-auto'
    $info.WorkingDirectory = $root
    $info.UseShellExecute = $false
    $info.CreateNoWindow = $true
    $info.EnvironmentVariables.Clear()
    $info.EnvironmentVariables['SystemRoot'] = Split-Path -Parent ([Environment]::GetFolderPath('System'))
    foreach ($key in $settings.Keys) { $info.EnvironmentVariables[$key] = $settings[$key] }
    return $info
}

if ($RunScheduled) {
    $info = New-SignerProcessInfo
    try { $process = [Diagnostics.Process]::Start($info) }
    finally { $info.EnvironmentVariables.Clear() }
    if ($null -eq $process) { throw 'The scheduled signer did not start.' }
    try {
        $process.WaitForExit()
        exit $process.ExitCode
    } finally { $process.Dispose() }
}

function Get-SignerCredential {
    $credential = Get-Credential -UserName $qualified -Message 'Enter the dedicated local TradingBot signer account password.'
    if ($null -eq $credential -or $credential.UserName -ine $qualified -or $credential.Password.Length -eq 0) {
        throw 'Credentials for the dedicated local signer account are required.'
    }
    return $credential
}

if ($RegisterStartup) {
    $launcher = Get-PhysicalItem (Join-Path $root 'start_local_signer.ps1')
    Assert-ProtectedAccess $launcher
    if ((Get-FileHash -LiteralPath $launcher.FullName -Algorithm SHA256).Hash -ine $ExpectedLauncherSha256) {
        throw 'The installed signer launcher does not match the reviewed SHA-256.'
    }
    $taskName = 'TradingBot Local Signer'
    $taskPath = '\'
    $powershell = Join-Path ([Environment]::GetFolderPath('System')) 'WindowsPowerShell\v1.0\powershell.exe'
    $arguments = '-NoLogo -NoProfile -NonInteractive -ExecutionPolicy RemoteSigned -File "{0}" -RunScheduled -ExpectedBinarySha256 {1} -ExpectedWalletAddress {2} -ExpectedOwnerAuthorityBase64 {3} -ExecutorSid {4}' -f
        $launcher.FullName, $ExpectedBinarySha256, $ExpectedWalletAddress, $ExpectedOwnerAuthorityBase64, $ExecutorSid
    $existingListener = @(Get-NetTCPConnection -LocalPort $signerPort -State Listen -ErrorAction SilentlyContinue).Count -gt 0
    $task = Get-ScheduledTask -TaskPath $taskPath -TaskName $taskName -ErrorAction SilentlyContinue
    if ($null -eq $task) {
        $action = New-ScheduledTaskAction -Execute $powershell -Argument $arguments -WorkingDirectory $root
        $trigger = New-ScheduledTaskTrigger -AtStartup
        $taskSettings = New-ScheduledTaskSettingsSet -ExecutionTimeLimit ([TimeSpan]::Zero) -RestartCount 5 `
            -RestartInterval (New-TimeSpan -Minutes 1) -MultipleInstances IgnoreNew -StartWhenAvailable `
            -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
        $taskPrincipal = New-ScheduledTaskPrincipal -UserId $qualified -LogonType Password -RunLevel Limited
        $definition = New-ScheduledTask -Action $action -Trigger $trigger -Settings $taskSettings -Principal $taskPrincipal
        $credential = Get-SignerCredential
        try {
            Register-ScheduledTask -TaskPath $taskPath -TaskName $taskName -InputObject $definition `
                -User $qualified -Password ($credential.GetNetworkCredential().Password) | Out-Null
        } finally { $credential = $null }
        $task = Get-ScheduledTask -TaskPath $taskPath -TaskName $taskName
    }
    if ($task.Principal.UserId -notin @($qualified, $signerSid) -or $task.Principal.LogonType -ne 'Password' -or
            $task.Principal.RunLevel -ne 'Limited' -or $task.State -eq 'Disabled' -or @($task.Actions).Count -ne 1 -or
            $task.Actions[0].Execute -ine $powershell -or $task.Actions[0].Arguments -cne $arguments -or
            $task.Actions[0].WorkingDirectory -ine $root -or @($task.Triggers).Count -ne 1 -or
            $task.Triggers[0].CimClass.CimClassName -ne 'MSFT_TaskBootTrigger' -or -not $task.Triggers[0].Enabled -or
            $task.Settings.ExecutionTimeLimit -ne 'PT0S' -or $task.Settings.MultipleInstances -ne 'IgnoreNew' -or
            $task.Settings.RestartCount -ne 5 -or $task.Settings.RestartInterval -ne 'PT1M') {
        throw 'The startup task configuration does not match the protected signer definition.'
    }
    if ($existingListener) {
        [pscustomobject]@{ startup_registered = $true; startup_verified = $false; port_already_in_use = $true }
        return
    }
    Start-ScheduledTask -TaskPath $taskPath -TaskName $taskName
    $clock = [Diagnostics.Stopwatch]::StartNew()
    while ($clock.Elapsed.TotalSeconds -lt 30) {
        $listening = @(Get-NetTCPConnection -LocalAddress '127.0.0.1' -LocalPort $signerPort -State Listen -ErrorAction SilentlyContinue)
        if ($listening.Count -eq 1 -and (Get-ScheduledTask -TaskPath $taskPath -TaskName $taskName).State -eq 'Running') {
            $owner = Get-CimInstance Win32_Process -Filter ('ProcessId={0}' -f $listening[0].OwningProcess)
            if ($null -ne $owner -and $owner.ExecutablePath -ieq $binaryFile.FullName -and
                    (Invoke-CimMethod -InputObject $owner -MethodName GetOwnerSid).Sid -eq $signerSid) {
                [pscustomobject]@{ startup_registered = $true; startup_verified = $true; signer_pid = $owner.ProcessId }
                return
            }
        }
        Start-Sleep -Milliseconds 500
    }
    $result = Get-ScheduledTaskInfo -TaskPath $taskPath -TaskName $taskName
    throw ('Startup task is registered, but the signer did not open its authenticated loopback listener. Task result: 0x{0:X8}.' -f $result.LastTaskResult)
}

$bridgeHealthy = Test-BridgeHealth
if (-not $Start) {
    [pscustomobject]@{
        configuration = 'matched'
        bridge_health = $bridgeHealthy
        wallet = $ExpectedWalletAddress
        signature_verified = $false
        started = $false
    }
    return
}

if (-not $bridgeHealthy) { throw 'The local reservation bridge health endpoint is unavailable.' }
if (@(Get-NetTCPConnection -LocalPort $signerPort -State Listen -ErrorAction SilentlyContinue).Count -gt 0) {
    throw 'The local signer port is already in use.'
}

$credential = Get-SignerCredential
$info = New-SignerProcessInfo
$info.LoadUserProfile = $true
$info.Domain = $env:COMPUTERNAME
$info.UserName = $signerName
$info.Password = $credential.Password
try {
    $process = [Diagnostics.Process]::Start($info)
} finally {
    $info.Password = $null
    $credential = $null
    $info.EnvironmentVariables.Clear()
}

if ($null -eq $process) { throw 'The signer process did not start.' }
$ready = $false
try {
    $clock = [Diagnostics.Stopwatch]::StartNew()
    while ($clock.Elapsed.TotalSeconds -lt 15 -and -not $process.HasExited) {
        $listening = @(Get-NetTCPConnection -LocalAddress '127.0.0.1' -LocalPort $signerPort -State Listen -ErrorAction SilentlyContinue)
        if (@($listening | Where-Object OwningProcess -eq $process.Id).Count -eq 1) {
            # The pinned Go signer authenticates the policy and keys before binding.
            $ready = $true
            [pscustomobject]@{
                configuration = 'matched'
                wallet = $ExpectedWalletAddress
                signature_verified = $true
                started = $true
                signer_pid = $process.Id
            }
            break
        }
        Start-Sleep -Milliseconds 250
    }
    if (-not $ready) {
        if ($process.HasExited) { throw ('The signer exited with code {0} before binding loopback.' -f $process.ExitCode) }
        throw 'The local signer did not open its authenticated loopback listener.'
    }
} finally {
    try {
        if (-not $ready -and -not $process.HasExited) { $process.Kill() }
    } finally { $process.Dispose() }
}
