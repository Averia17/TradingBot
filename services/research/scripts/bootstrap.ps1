$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

$taskRoot = Split-Path -Parent $PSScriptRoot
Push-Location $taskRoot
try {
    & uv run --no-project --python 3.12 python scripts/upstream.py bootstrap
    if ($LASTEXITCODE -ne 0) { throw 'Nautilus reference verification failed' }
    & uv run --no-project --python 3.12 python -m tradingbot.tradingagents_worker_runtime install
    if ($LASTEXITCODE -ne 0) { throw 'TradingAgents worker engine build failed' }
    & uv sync --frozen --extra evaluation
    if ($LASTEXITCODE -ne 0) { throw 'Dependency installation failed' }
    & uv run --frozen --extra evaluation tradingbot doctor
    if ($LASTEXITCODE -ne 0) { throw 'Component check failed' }
} finally {
    Pop-Location
}
