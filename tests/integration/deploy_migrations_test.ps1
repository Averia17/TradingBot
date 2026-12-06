#requires -Version 7.0
$ErrorActionPreference = 'Stop'
$id = [guid]::NewGuid().ToString('N').Substring(0, 12)
$project = "tradingbot-migration-test-$id"
$directory = [IO.Directory]::CreateDirectory((Join-Path ([IO.Path]::GetTempPath()) $project))
$envFile = Join-Path $directory.FullName 'prod.env'
$fixtureSecret = Join-Path $directory.FullName 'db-password'
[IO.File]::WriteAllText($fixtureSecret, 'migration-synthetic-password')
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
                $name = $Matches[1]
                if ($name -match '_DB_PASSWORD_FILE$') {
                    "$name='$($fixtureSecret.Replace([char]92, [char]47))'"
                } else {
                    "$name=migration-test-only"
                }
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

    $services = @(Invoke-TestCompose config --services)
    $liveServices = @(Invoke-TestCompose --profile live config --services)
    if ($services -contains 'jupiter-autotrade' -or $liveServices -notcontains 'jupiter-autotrade') {
        throw 'Autotrading must require explicit live profile activation.'
    }
    $rendered = (Invoke-TestCompose --profile live config --format json) | Out-String | ConvertFrom-Json
    if (-not $rendered.services.'jupiter-autotrade'.read_only -or
        $rendered.services.'jupiter-autotrade'.environment.PSObject.Properties['TRADINGBOT_JUPITER_API_KEY'] -or
        $rendered.services.'trading-api'.environment.PSObject.Properties['TRADINGBOT_RESEARCH_WORKER_TOKEN'] -or
        $rendered.services.'jupiter-reservation-db'.environment.PSObject.Properties['POSTGRES_PASSWORD'] -or
        -not $rendered.secrets.reservation_db_password.file) {
        throw 'Production services must receive sensitive values only through mounted files.'
    }

    Invoke-TestCompose up --detach --no-build --wait --wait-timeout 60 jupiter-reservation-db jupiter-submission-db
    Invoke-TestCompose run --rm --no-deps jupiter-db-migrate
    Invoke-TestCompose run --rm --no-deps jupiter-db-migrate

    $reservation = Invoke-TestCompose exec -T jupiter-reservation-db psql -U reservation -d live_reservation -Atqc 'SELECT count(*) FROM jupiter_schema_migrations'
    $submission = Invoke-TestCompose exec -T jupiter-submission-db psql -U submission -d live_submission -Atqc 'SELECT count(*) FROM jupiter_schema_migrations'
    $budgetInReservations = Invoke-TestCompose exec -T jupiter-reservation-db psql -U reservation -d live_reservation -Atqc "SELECT to_regclass('jupiter_signer_budget_charges') IS NOT NULL"
    $budgetInSubmissions = Invoke-TestCompose exec -T jupiter-submission-db psql -U submission -d live_submission -Atqc "SELECT to_regclass('jupiter_signer_budget_charges') IS NOT NULL"
    if ($budgetInReservations -ne 'f' -or $budgetInSubmissions -ne 'f') {
        throw 'The independent signer budget must not be migrated into either executor database.'
    }
    $sqlRoot = Join-Path $PSScriptRoot '../../services/venue-quotes/internal'
    if ([int]$reservation -ne @(Get-ChildItem -LiteralPath (Join-Path $sqlRoot 'jupiter_signing') -Filter '*.sql').Count -or
        [int]$submission -ne @(Get-ChildItem -LiteralPath (Join-Path $sqlRoot 'jupiter_execution') -Filter '*.sql').Count) {
        throw 'Migration records did not match the SQL bundled with the deployment.'
    }

    foreach ($store in @(
        @{ Service = 'jupiter-reservation-db'; Role = 'reservation'; Database = 'live_reservation'; Expected = $reservation },
        @{ Service = 'jupiter-submission-db'; Role = 'submission'; Database = 'live_submission'; Expected = $submission }
    )) {
        Invoke-TestCompose exec -T $store.Service createdb -U $store.Role restored_journal
        Invoke-TestCompose exec -T $store.Service pg_dump -U $store.Role -Fc -f /tmp/journal.dump $store.Database
        Invoke-TestCompose exec -T $store.Service pg_restore -U $store.Role -d restored_journal --exit-on-error /tmp/journal.dump
        $restored = Invoke-TestCompose exec -T $store.Service psql -U $store.Role -d restored_journal -Atqc 'SELECT count(*) FROM jupiter_schema_migrations'
        if ($restored -ne $store.Expected) {
            throw 'The restored journal lost its migration history.'
        }
    }
    Write-Output 'Production database migrations passed twice and both journals were restored from backups in an isolated project.'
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
        [IO.File]::Delete($fixtureSecret)
        $directory.Delete()
    }
}
