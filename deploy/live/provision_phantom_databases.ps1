#requires -Version 7.0
[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [string] $OperationDirectory,

    [ValidateRange(1, 65535)]
    [int] $ReservationPort = 18671,

    [ValidateRange(1, 65535)]
    [int] $SubmissionPort = 18672
)

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

if (!$IsWindows -or $ReservationPort -eq $SubmissionPort) {
    throw 'Use this provisioner on Windows and choose two different ports.'
}

$operation = Get-Item -LiteralPath $OperationDirectory -Force
if ($operation -isnot [IO.DirectoryInfo] -or $operation.FullName -notmatch '^[A-Za-z]:[\\/]' -or
    $operation.FullName -match "['`r`n]") {
    throw 'Use an existing local operation directory with an ordinary path.'
}
for ($parent = $operation; $null -ne $parent; $parent = $parent.Parent) {
    if (($parent.Attributes -band [IO.FileAttributes]::ReparsePoint) -or
        (Test-Path -LiteralPath (Join-Path $parent.FullName '.git'))) {
        throw 'Use an operation directory outside Git with ordinary directories along its path.'
    }
}

function Write-ProtectedFile([string] $Path, [string] $Content, [bool] $Replace) {
    $tempPath = Join-Path $operation.FullName ('phantom-write-' + [Guid]::NewGuid().ToString('N') + '.tmp')
    try {
        [IO.File]::Open($tempPath, 'CreateNew', 'Write', 'None').Dispose()
        $acl = [Security.AccessControl.FileSecurity]::new()
        $acl.SetAccessRuleProtection($true, $false)
        $operator = [Security.Principal.WindowsIdentity]::GetCurrent().User
        foreach ($identity in @($operator, [Security.Principal.SecurityIdentifier]::new('S-1-5-18'))) {
            $acl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new($identity, 'FullControl', 'Allow'))
        }
        Set-Acl -LiteralPath $tempPath -AclObject $acl
        [IO.File]::WriteAllText($tempPath, $Content, [Text.UTF8Encoding]::new($false))
        [IO.File]::Move($tempPath, $Path, $Replace)
    } finally {
        if ([IO.File]::Exists($tempPath)) { [IO.File]::Delete($tempPath) }
    }
}

function Test-ExistingOperationFile([string] $Path, [long] $MaxBytes) {
    if (!(Test-Path -LiteralPath $Path)) { return $false }
    $file = Get-Item -LiteralPath $Path -Force
    if ($file -isnot [IO.FileInfo] -or $file.Length -gt $MaxBytes -or
        ($file.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw 'An existing operation file must be a bounded regular file.'
    }
    return $true
}

$context = & docker context show
if ($LASTEXITCODE -ne 0) { throw 'Could not determine the Docker context.' }
$endpoint = & docker context inspect $context --format '{{ .Endpoints.docker.Host }}'
if ($LASTEXITCODE -ne 0 -or $endpoint -notmatch '^npipe://') {
    throw 'Select a local Windows Docker context for the isolated Phantom databases.'
}
if ($env:DOCKER_HOST) {
    throw 'Clear DOCKER_HOST before provisioning the local Phantom databases.'
}

$digest = [Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($operation.FullName.ToUpperInvariant()))
$project = 'tradingbot-phantom-live-' + [Convert]::ToHexString($digest, 0, 8).ToLowerInvariant()
$compose = Join-Path $PSScriptRoot 'phantom_databases.compose.yaml'
$metadataPath = Join-Path $operation.FullName 'phantom_database_project.json'
$settingsPath = Join-Path $operation.FullName 'phantom.env'
$credentialPaths = @(
    (Join-Path $operation.FullName 'phantom_reservation_password')
    (Join-Path $operation.FullName 'phantom_submission_password')
)
$variableNames = @(
    'PHANTOM_LIVE_RESERVATION_PORT', 'PHANTOM_LIVE_SUBMISSION_PORT',
    'PHANTOM_LIVE_RESERVATION_PASSWORD_FILE', 'PHANTOM_LIVE_SUBMISSION_PASSWORD_FILE'
)
$lockPath = Join-Path $operation.FullName 'phantom_database_setup.lock'
$null = Test-ExistingOperationFile $lockPath 1
$lock = [IO.File]::Open($lockPath, 'OpenOrCreate', 'ReadWrite', 'None')
try {
    $metadataExists = Test-ExistingOperationFile $metadataPath 1024
    $existingContainers = @(& docker --context $context ps -a --filter "label=com.docker.compose.project=$project" --quiet)
    if ($LASTEXITCODE -ne 0) { throw 'Could not inspect containers in the isolated database project.' }
    $existingVolumes = @(& docker --context $context volume ls --filter "label=com.docker.compose.project=$project" --quiet)
    if ($LASTEXITCODE -ne 0) { throw 'Could not inspect volumes in the isolated database project.' }
    if (!$metadataExists -and ($existingContainers.Count -gt 0 -or $existingVolumes.Count -gt 0)) {
        throw 'Existing database containers or volumes lack the recorded operation settings. Preserve and recover them before starting.'
    }
    if ($metadataExists) {
        $metadata = Get-Content -LiteralPath $metadataPath -Raw | ConvertFrom-Json -AsHashtable
        if ($metadata['project'] -cne $project -or $metadata['reservation_port'] -ne $ReservationPort -or
            $metadata['submission_port'] -ne $SubmissionPort) {
            throw 'The operation directory already pins a database project and its ports.'
        }
        # Older metadata treats an existing Compose volume as durable state.
        $initialized = if ($metadata.ContainsKey('initialized')) { $metadata['initialized'] -eq $true } else { $existingVolumes.Count -gt 0 }
        if ($initialized -and ("$($project)_reservation-data" -notin $existingVolumes -or
                "$($project)_submission-data" -notin $existingVolumes)) {
            throw 'An initialized operation is missing a database volume. Restore it before provisioning.'
        }
    }
    foreach ($container in $existingContainers) {
        $origin = & docker --context $context inspect --format '{{ index .Config.Labels "com.docker.compose.project.working_dir" }}' $container
        if ($LASTEXITCODE -ne 0 -or $origin -ne $operation.FullName) {
            throw 'An existing container belongs to a different operation directory.'
        }
    }
    $passwords = foreach ($credentialPath in $credentialPaths) {
        if (!(Test-ExistingOperationFile $credentialPath 128)) {
            if ($existingContainers.Count -gt 0 -or $existingVolumes.Count -gt 0) {
                throw 'An existing database password file is missing. Restore the original credential before starting.'
            }
            $secret = [Convert]::ToHexString([Security.Cryptography.RandomNumberGenerator]::GetBytes(32)).ToLowerInvariant()
            Write-ProtectedFile $credentialPath $secret $false
        }
        $password = [IO.File]::ReadAllText($credentialPath)
        if ($password -cnotmatch '^[0-9a-f]{64}$') {
            throw 'A local database password file has an invalid format.'
        }
        $password
    }
    if ($passwords[0] -ceq $passwords[1]) { throw 'Use separate database passwords.' }

    $settingsExist = Test-ExistingOperationFile $settingsPath 16384
    $builder = [Text.StringBuilder]::new()
    if ($settingsExist) { $null = $builder.Append([IO.File]::ReadAllText($settingsPath)) }
    $urls = [ordered]@{
        TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL = ('postgresql://phantom_reservation:{0}@127.0.0.1:{1}/tradingbot_live_reservation?sslmode=disable' -f $passwords[0], $ReservationPort)
        TRADINGBOT_JUPITER_SUBMISSION_DATABASE_URL = ('postgresql://phantom_submission:{0}@127.0.0.1:{1}/tradingbot_live_submission?sslmode=disable' -f $passwords[1], $SubmissionPort)
    }
    $changed = $false
    foreach ($name in $urls.Keys) {
        $entries = @([regex]::Matches($builder.ToString(), "(?m)^[ \t]*$name[ \t]*=(.*?)[\r]*$"))
        if ($entries.Count -gt 1 -or ($entries.Count -eq 1 -and $entries[0].Groups[1].Value -cne $urls[$name])) {
            throw "Existing setting differs from the isolated database: $name."
        }
        if ($entries.Count -eq 0) {
            if ($builder.Length -gt 0 -and $builder[$builder.Length - 1] -ne "`n") { $null = $builder.AppendLine() }
            $null = $builder.AppendLine("$name=$($urls[$name])")
            $changed = $true
        }
    }
    if (!$metadataExists) {
        $metadata = @{ project = $project; reservation_port = $ReservationPort; submission_port = $SubmissionPort; initialized = $false }
        Write-ProtectedFile $metadataPath ($metadata | ConvertTo-Json -Compress) $false
    }
    $composeInputs = Join-Path $operation.FullName 'phantom_database_inputs.env'
    $inputsExist = Test-ExistingOperationFile $composeInputs 4096
    $inputValues = @($ReservationPort, $SubmissionPort, $credentialPaths[0], $credentialPaths[1])
    $inputs = for ($i = 0; $i -lt $variableNames.Length; $i++) {
        if ([Environment]::GetEnvironmentVariable($variableNames[$i], 'Process')) {
            throw 'Clear PHANTOM_LIVE database overrides from the invoking environment.'
        }
        "$($variableNames[$i])='$($inputValues[$i])'"
    }
    Write-ProtectedFile $composeInputs ($inputs -join "`n") $inputsExist
    $dockerArgs = @('--context', $context, 'compose', '--project-directory', $operation.FullName,
        '--env-file', $composeInputs, '-p', $project, '-f', $compose)
    & docker @dockerArgs config --quiet
    if ($LASTEXITCODE -ne 0) { throw 'The isolated database Compose settings failed validation.' }
    & docker @dockerArgs up -d --no-recreate --wait --wait-timeout 60
    if ($LASTEXITCODE -ne 0) { throw 'The isolated database project did not become ready.' }
    foreach ($service in @('reservation', 'submission')) {
        $query = 'PGPASSWORD="$(cat "$POSTGRES_PASSWORD_FILE")" psql -h 127.0.0.1 -U "$POSTGRES_USER" -d "$POSTGRES_DB" -v ON_ERROR_STOP=1 -Atc "SELECT 1"'
        $health = & docker @dockerArgs exec -T $service sh -c $query
        if ($LASTEXITCODE -ne 0 -or ($health -join '') -cne '1') {
            throw "Authenticated readiness failed for the isolated $service database."
        }
    }
    if (!$metadata.ContainsKey('initialized') -or !$metadata['initialized']) {
        $metadata['initialized'] = $true
        Write-ProtectedFile $metadataPath ($metadata | ConvertTo-Json -Compress) $true
    }
    if ($changed) { Write-ProtectedFile $settingsPath $builder.ToString() $settingsExist }
    Write-Output "Both isolated Phantom databases accepted authenticated reads in project $project."
} finally {
    $lock.Dispose()
}
