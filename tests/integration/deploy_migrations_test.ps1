#requires -Version 7.0
$ErrorActionPreference = 'Stop'
$id = [guid]::NewGuid().ToString('N').Substring(0, 12)
$project = "tradingbot-migration-test-$id"
$directory = [IO.Directory]::CreateDirectory((Join-Path ([IO.Path]::GetTempPath()) $project))
$envFile = Join-Path $directory.FullName 'prod.env'
$deployDirectory = [IO.Path]::GetFullPath((Join-Path $PSScriptRoot '../../deploy'))
$compose = @('compose', '--project-name', $project, '--env-file', $envFile,
    '--file', (Join-Path $deployDirectory 'compose.prod.yaml'))

function Invoke-TestCompose {
    & docker @compose @args
    if ($LASTEXITCODE -ne 0) {
        throw "Docker Compose $($args[0]) failed (exit $LASTEXITCODE)."
    }
}

$inherited = Get-ChildItem Env: | Where-Object { $_.Name -match '^(TRADINGBOT_|COMPOSE_)' }
try {
    foreach ($variable in $inherited) {
        [Environment]::SetEnvironmentVariable($variable.Name, $null, 'Process')
    }
    $values = Get-Content -LiteralPath (Join-Path $deployDirectory '.env.prod.example') |
        ForEach-Object {
            if ($_ -match '^(TRADINGBOT_PROD_[A-Z0-9_]+)=$') {
                "$($Matches[1])=migration-test-only"
            }
        }
    [IO.File]::WriteAllLines($envFile, [string[]]$values)
    $shell = 'sh'
    if ($IsWindows) {
        $gitShell = Join-Path $env:ProgramFiles 'Git/bin/sh.exe'
        if (Test-Path -LiteralPath $gitShell -PathType Leaf) {
            $shell = $gitShell
        }
    }
    $pipeline = (Join-Path $deployDirectory 'deploy_prod.sh').Replace('\', '/')
    & $shell $pipeline --env-file ($envFile.Replace('\', '/')) --validate-only
    if ($LASTEXITCODE -ne 0) {
        throw "Production deployment configuration validation failed (exit $LASTEXITCODE)."
    }

    $prodImages = @(Invoke-TestCompose config --images | Where-Object { $_ -like 'tradingbot-*/*' })
    $devImages = @(& docker compose --project-name tradingbot-dev --file (Join-Path $deployDirectory 'compose.yaml') config --images |
        Where-Object { $_ -like 'tradingbot-*/*' })
    if ($LASTEXITCODE -ne 0 -or $prodImages.Count -eq 0 -or $devImages.Count -eq 0 -or
        ($prodImages -notlike 'tradingbot-prod/*') -or ($devImages -notlike 'tradingbot-dev/*')) {
        throw 'Development and production must use separate application images.'
    }

    Invoke-TestCompose up --detach --no-build --wait --wait-timeout 60 jupiter-reservation-db jupiter-submission-db
    Invoke-TestCompose run --rm --no-deps jupiter-db-migrate
    Invoke-TestCompose run --rm --no-deps jupiter-db-migrate

    $reservation = Invoke-TestCompose exec -T jupiter-reservation-db psql -U reservation -d live_reservation -Atqc 'SELECT count(*) FROM jupiter_schema_migrations'
    $submission = Invoke-TestCompose exec -T jupiter-submission-db psql -U submission -d live_submission -Atqc 'SELECT count(*) FROM jupiter_schema_migrations'
    $sqlRoot = Join-Path $PSScriptRoot '../../services/venue-quotes/internal'
    if ([int]$reservation -ne @(Get-ChildItem -LiteralPath (Join-Path $sqlRoot 'jupiter_signing') -Filter '*.sql').Count -or
        [int]$submission -ne @(Get-ChildItem -LiteralPath (Join-Path $sqlRoot 'jupiter_execution') -Filter '*.sql').Count) {
        throw 'Migration records did not match the SQL bundled with the deployment.'
    }
    Write-Output 'Production database migrations passed twice in an isolated project.'
} finally {
    try {
        if (Test-Path -LiteralPath $envFile -PathType Leaf) {
            Invoke-TestCompose down --volumes
        }
    } finally {
        foreach ($variable in $inherited) {
            [Environment]::SetEnvironmentVariable($variable.Name, $variable.Value, 'Process')
        }
        [IO.File]::Delete($envFile)
        $directory.Delete()
    }
}
