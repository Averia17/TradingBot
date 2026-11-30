[CmdletBinding()]
param(
    [Parameter(Mandatory)]
    [string]$Output,
    [ValidateNotNullOrEmpty()]
    [string[]]$Symbols,
    [string]$SecUserAgent = $env:TRADINGBOT_SEC_USER_AGENT,
    [string]$CashUSD = "1000"
)

$ErrorActionPreference = "Stop"
$research = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot "..")).Path
$tradingApi = (Resolve-Path -LiteralPath (Join-Path $research "../trading-api")).Path
$outputRoot = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Output)
$secPath = Join-Path $outputRoot "sec-archive.json"
$newsPath = Join-Path $outputRoot "issuer-news.json"
$prepared = Join-Path $outputRoot "snapshot"

if ([string]::IsNullOrWhiteSpace($SecUserAgent)) {
    throw "Set -SecUserAgent or TRADINGBOT_SEC_USER_AGENT with your organization's contact information"
}
New-Item -Path $outputRoot -ItemType Directory | Out-Null
$secArgs = @("--user-agent", $SecUserAgent, "--out", $secPath)
if ($Symbols) {
    $secArgs += @("--symbols", ($Symbols -join ","))
}
$secCapture = go -C $tradingApi run -mod=readonly ./cmd/research-sec-capture @secArgs
if ($LASTEXITCODE -ne 0) {
    throw "SEC capture failed"
}
$Symbols = ($secCapture | ConvertFrom-Json).symbols
$secPin = (Get-FileHash -LiteralPath $secPath -Algorithm SHA256).Hash.ToLowerInvariant()
$sources = @("--source", $secPath, $secPin)

# Use the existing issuer feeds when available. The other symbols use SEC notices.
$symsWithFeeds = @($Symbols | Where-Object { $_ -in @("NVDA", "AAPL", "MSFT") })
if ($symsWithFeeds.Count -gt 0) {
    $issuerNews = go -C $tradingApi run -mod=readonly ./cmd/research-news-capture --symbols ($symsWithFeeds -join ",")
    if ($LASTEXITCODE -ne 0) {
        throw "Issuer news capture failed"
    }
    [IO.File]::WriteAllLines($newsPath, [string[]]$issuerNews, [Text.UTF8Encoding]::new($false))
    $newsPin = (Get-FileHash -LiteralPath $newsPath -Algorithm SHA256).Hash.ToLowerInvariant()
    $sources += @("--source", $newsPath, $newsPin)
}

uv --directory $research run --offline --frozen tradingbot prepare-research --symbols @Symbols @sources --cash-usd $CashUSD --output $prepared
if ($LASTEXITCODE -ne 0) {
    throw "Research snapshot preparation failed"
}
