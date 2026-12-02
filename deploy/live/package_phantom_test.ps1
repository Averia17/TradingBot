#requires -Version 7.0

$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

function Invoke-FixtureGit([string[]] $Arguments) {
    $result = & git -C $fixture @Arguments
    if ($LASTEXITCODE -ne 0) {
        throw 'Git fixture setup failed.'
    }
    return $result
}

function Assert-RefusedPackage([string] $Expected, [string] $Commit, [string] $Target) {
    try {
        & $packager -Commit $Commit -OutputDirectory $Target
        throw 'Expected release packaging to fail.'
    } catch {
        if ($_.Exception.Message -cne $Expected -or (Test-Path -LiteralPath $Target)) {
            throw
        }
    }
}

$temp = (Get-Item -LiteralPath ([IO.Path]::GetTempPath())).FullName
$sandbox = [IO.Directory]::CreateDirectory((Join-Path $temp ('phantom-package-test-' + [Guid]::NewGuid().ToString('N'))))
try {
    $fixture = [IO.Directory]::CreateDirectory((Join-Path $sandbox.FullName 'checkout')).FullName
    $component = Join-Path $fixture 'services/venue-quotes'
    $source = [IO.Directory]::CreateDirectory((Join-Path $component 'cmd/jupiter-phantom')).FullName
    $scripts = [IO.Directory]::CreateDirectory((Join-Path $fixture 'deploy/live')).FullName
    $packager = Join-Path $scripts 'package_phantom.ps1'
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'package_phantom.ps1') -Destination $packager
    $goVersion = (& go env GOVERSION).Trim()
    if ($LASTEXITCODE -ne 0 -or $goVersion -cnotmatch '^go[0-9]+\.[0-9]+\.[0-9]+$') {
        throw 'The fixture requires a released Go toolchain.'
    }
    Set-Content -LiteralPath (Join-Path $component 'go.mod') -Value "module phantom-release-fixture`n`ngo $($goVersion.Substring(2))" -Encoding utf8NoBOM
    $mainSource = @'
package main

import "os"

func main() {
    if len(os.Args) < 2 || os.Getenv("TRADINGBOT_TEST_DATABASE_URL") != "" ||
        os.Getenv("TRADINGBOT_JUPITER_WALLET_SEED_B64") != "" {
        os.Exit(1)
    }
    switch os.Args[1] {
    case "--preflight":
        if len(os.Args) != 2 || os.Getenv("TRADINGBOT_JUPITER_WALLET") != "11111111111111111111111111111111" ||
            os.Getenv("TRADINGBOT_JUPITER_API_KEY") != "" {
            os.Exit(2)
        }
    case "--inspect-build-route":
        if len(os.Args) != 4 || os.Args[2] != "BUY" || os.Args[3] != "1000000" ||
            os.Getenv("TRADINGBOT_JUPITER_WALLET") != "11111111111111111111111111111111" ||
            os.Getenv("TRADINGBOT_JUPITER_API_KEY") != "synthetic-private-input" ||
            os.Getenv("TRADINGBOT_JUPITER_APPROVAL_SEED_B64") != "" {
            os.Exit(3)
        }
    case "--check-manual-build", "--manual-build":
        if len(os.Args) != 2 || os.Getenv("TRADINGBOT_JUPITER_API_KEY") != "synthetic-private-input" ||
            os.Getenv("TRADINGBOT_JUPITER_SUBMISSION_DATABASE_URL") != "postgresql://executor@db.example.invalid/live_submission" ||
            os.Getenv("TRADINGBOT_JUPITER_OWNER_POLICY_PATH") == "" {
            os.Exit(4)
        }
    default:
        os.Exit(5)
    }
}
'@
    Set-Content -LiteralPath (Join-Path $source 'main.go') -Value $mainSource -Encoding utf8NoBOM
    Set-Content -LiteralPath (Join-Path $fixture '.gitignore') -Value '.env' -Encoding utf8NoBOM
    @'
package main

import (
    "os"
    "testing"
)

func TestIsolatedReleaseEnvironment(t *testing.T) {
    for _, name := range []string{"TRADINGBOT_TEST_DATABASE_URL", "TRADINGBOT_TEST_SOLANA_RPC_URL", "AWS_ACCESS_KEY_ID", "GOFLAGS"} {
        if _, found := os.LookupEnv(name); found {
            t.Errorf("release inherited %s", name)
        }
    }
    if os.Getenv("GOPROXY") != "off" || os.Getenv("CGO_ENABLED") != "0" {
        t.Error("release build environment is not offline and CGO-disabled")
    }
}
'@ | Set-Content -LiteralPath (Join-Path $source 'main_test.go') -Encoding utf8NoBOM
    Invoke-FixtureGit -Arguments @('init', '--quiet')
    Invoke-FixtureGit -Arguments @('config', 'core.autocrlf', 'false')
    $hooks = [IO.Directory]::CreateDirectory((Join-Path $sandbox.FullName 'empty-hooks')).FullName
    Invoke-FixtureGit -Arguments @('add', '--all')
    Invoke-FixtureGit -Arguments @('-c', 'user.name=Release Test', '-c', 'user.email=release-test@example.invalid',
        '-c', 'commit.gpgsign=false', '-c', "core.hooksPath=$hooks", 'commit', '--quiet', '-m', 'Fixture source')
    $commit = Invoke-FixtureGit -Arguments @('rev-parse', 'HEAD')
    $target = Join-Path $sandbox.FullName 'release'
    Assert-RefusedPackage 'Select the full commit hash of the current checkout.' ('0' * $commit.Length) $target
    Assert-RefusedPackage 'Place the release directory outside the checkout.' $commit (Join-Path $fixture 'release')

    Set-Content -LiteralPath (Join-Path $source 'extra.go') -Value 'package main' -Encoding utf8NoBOM
    Assert-RefusedPackage 'Release packaging requires a clean checkout, including untracked files.' $commit $target
    Remove-Item -LiteralPath (Join-Path $source 'extra.go')
    Add-Content -LiteralPath (Join-Path $source 'main.go') -Value '// Tracked local edit' -Encoding utf8NoBOM
    Assert-RefusedPackage 'Release packaging requires a clean checkout, including untracked files.' $commit $target
    Set-Content -LiteralPath (Join-Path $source 'main.go') -Value $mainSource -Encoding utf8NoBOM

    Set-Content -LiteralPath (Join-Path $component '.env') -Value 'FIXTURE_ONLY=local-sentinel' -Encoding utf8NoBOM
    $previous = @{}
    try {
        foreach ($name in @('TRADINGBOT_TEST_DATABASE_URL', 'TRADINGBOT_TEST_SOLANA_RPC_URL', 'AWS_ACCESS_KEY_ID',
                'TRADINGBOT_JUPITER_WALLET_SEED_B64', 'GOFLAGS')) {
            $previous[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
            [Environment]::SetEnvironmentVariable($name, 'release-must-not-inherit-this', 'Process')
        }
        & $packager -Commit $commit -OutputDirectory $target
        $manifestHash = (Get-FileHash -LiteralPath (Join-Path $target 'release.json') -Algorithm SHA256).Hash.ToLowerInvariant()
        $verifier = Join-Path $PSScriptRoot 'verify_phantom.ps1'
        & $verifier -ReleaseDirectory $target -ExpectedManifestSha256 $manifestHash
        & $verifier -ReleaseDirectory $target -ExpectedManifestSha256 $manifestHash -Preflight -Wallet '11111111111111111111111111111111'
        $operation = [IO.Directory]::CreateDirectory((Join-Path $sandbox.FullName 'operation')).FullName
        $settings = Join-Path $operation 'phantom.env'
        $wallet = '11111111111111111111111111111111'
        $route = @{
            owner = $wallet
            execution_transport = 'solana_rpc'
            nvdax_clmm = @{ route_instruction_format = 'route_v2' }
        }
        @{ ids = @{ owner = $wallet }; buy_route = $route; sell_route = $route } |
            ConvertTo-Json -Depth 5 | Set-Content -LiteralPath (Join-Path $operation 'phantom_routes.json') -Encoding utf8NoBOM
        @{ owner = $wallet; routes = @(@{}, @{}) } |
            ConvertTo-Json | Set-Content -LiteralPath (Join-Path $operation 'owner_policy.json') -Encoding utf8NoBOM
        $approval = [Convert]::ToBase64String([byte[]]::new(32))
        $policyKey = [Convert]::ToBase64String([byte[]](1..32))
        $signature = [Convert]::ToBase64String([byte[]]::new(64))
        $entries = @(
            'TRADINGBOT_JUPITER_API_KEY=synthetic-private-input'
            'TRADINGBOT_SOLANA_RPC_URL=https://rpc.example.invalid'
            'TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL=postgresql://reservation@db.example.invalid/live_reservation'
            'TRADINGBOT_JUPITER_SUBMISSION_DATABASE_URL=postgresql://executor@db.example.invalid/live_submission'
            "TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY=$approval"
            "TRADINGBOT_JUPITER_APPROVAL_SEED_B64=$approval"
            "TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY=$policyKey"
            "TRADINGBOT_JUPITER_OWNER_POLICY_SIGNATURE_B64=$signature"
            'TRADINGBOT_JUPITER_OWNER_POLICY_PATH=owner_policy.json'
            'TRADINGBOT_JUPITER_PHANTOM_CONFIG_PATH=phantom_routes.json'
        )
        Set-Content -LiteralPath $settings -Value $entries -Encoding utf8NoBOM
        $verifyArgs = @{ ReleaseDirectory = $target; ExpectedManifestSha256 = $manifestHash; SettingsFile = $settings }
        & $verifier @verifyArgs -CheckManualBuild
        & $verifier @verifyArgs -InspectBuildRoute -Wallet $wallet -Side BUY -RawAmount 1000000
        & $verifier @verifyArgs -ProbeManualBuild
        & $verifier @verifyArgs -ManualBuild
        $developmentArgs = $verifyArgs.Clone()
        $developmentArgs.SettingsFile = Join-Path $component '.env'
        try {
            & $verifier @developmentArgs -CheckManualBuild
            throw 'The verified launcher accepted development settings.'
        } catch {
            if ($_.Exception.Message -cne 'Use an operation settings directory outside Git with ordinary directories along its path.') { throw }
        }
        Add-Content -LiteralPath $settings -Value 'TRADINGBOT_JUPITER_WALLET_SEED_B64=forbidden' -Encoding utf8NoBOM
        try {
            & $verifier @verifyArgs -CheckManualBuild
            throw 'The operation settings accepted a wallet seed.'
        } catch {
            if ($_.Exception.Message -cne 'Operation settings contain an unknown assignment.') { throw }
        }
        Set-Content -LiteralPath $settings -Value ($entries -replace '/live_submission$', '/live_reservation') -Encoding utf8NoBOM
        try {
            & $verifier @verifyArgs -CheckManualBuild
            throw 'The operation settings accepted a shared database name.'
        } catch {
            if ($_.Exception.Message -cne 'Reservation and submission must name different live databases.') { throw }
        }
        Set-Content -LiteralPath $settings -Value ($entries -replace '/live_submission$', '/live_submission?dbname=live_reservation') -Encoding utf8NoBOM
        try {
            & $verifier @verifyArgs -CheckManualBuild
            throw 'The operation settings accepted a database query override.'
        } catch {
            if ($_.Exception.Message -cne 'A PostgreSQL URL has an unsupported or duplicate connection option.') { throw }
        }
    } finally {
        foreach ($name in $previous.Keys) {
            [Environment]::SetEnvironmentVariable($name, $previous[$name], 'Process')
        }
    }
    $manifestPath = Join-Path $target 'release.json'
    $manifest = Get-Content -Raw -LiteralPath $manifestPath | ConvertFrom-Json
    $binaryPath = Join-Path $target $manifest.binary.file
    $binaryHash = (Get-FileHash -LiteralPath $binaryPath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($manifest.schema_version -cne '1.0' -or $manifest.component -cne 'jupiter-phantom' -or
        $manifest.source_commit -cne $commit -or $manifest.go_version -cne $goVersion -or
        $manifest.binary.sha256 -cne $binaryHash -or $manifest.checks.Count -ne 4 -or
        @(Get-ChildItem -LiteralPath $target -Force).Count -ne 2) {
        throw 'Unexpected release artifact or manifest.'
    }
    try {
        & $packager -Commit $commit -OutputDirectory $target
        throw 'Expected existing publication to be refused.'
    } catch {
        if ($_.Exception.Message -cne 'Choose a new release directory.') {
            throw
        }
    }
    'Packager verified against a disposable Git repository.'
} finally {
    $cleanup = Get-Item -LiteralPath $sandbox.FullName -Force
    if ($cleanup.Parent.FullName -ceq $temp -and $cleanup.Name -cmatch '^phantom-package-test-[0-9a-f]{32}$' -and
        -not ($cleanup.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        Remove-Item -LiteralPath $cleanup.FullName -Recurse -Force
    }
}
