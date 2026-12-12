import json
from datetime import UTC, datetime, timedelta
from io import StringIO

import pytest
from mocks import model_config
from service import SERVICE, cli


def test_analyze_success(tmp_path, model_server):
    result, output, usage, requests = analyze(tmp_path, model_server, proposals())
    assert result.returncode == 0, result.stderr.decode()
    batch = json.loads(result.stdout)
    assert batch == json.loads((output / "intents.json").read_bytes())
    assert batch["execution_mode"] == "research"
    assert batch["intents"][0]["notional_usd"] == "100.00000001"
    assert batch["intents"][0]["decision_id"] != batch["run_id"]
    assert json.loads(usage.read_bytes())["llm_calls"] == 2
    assert len(requests) == 2


def test_analyze_with_fresh_wallet_snapshot_from_stdin(tmp_path, model_server, monkeypatch):
    url, answers, requests = model_server
    answers.extend(("Synthetic TSLA issuer report.", json.dumps(proposals(notional_usd="25"))))
    portfolio = json.loads((SERVICE / "examples/portfolio-1000.json").read_bytes())
    portfolio.update(
        as_of=datetime.now(UTC).isoformat(), cash_usd="89.776119", reserved_cash_usd="10", max_position_pct="1",
    )
    monkeypatch.setattr("sys.stdin", StringIO(json.dumps(portfolio)))
    result = cli(
        tmp_path, "analyze", "--portfolio", "-", "--symbols", "TSLA", "--max-calls", "2",
        "--config", model_config(tmp_path, url), "--output", tmp_path / "wallet-analysis",
        TRADINGAGENTS_MODEL_API_KEY="fixture-model-key",
    )
    assert result.returncode == 0, result.stderr.decode()
    assert len(requests) == 2
    saved = json.loads((tmp_path / "wallet-analysis" / "portfolio.json").read_bytes())
    assert saved["cash_usd"] == "89.776119"
    assert saved["reserved_cash_usd"] == "10"


def test_analyze_rejects_stale_wallet_snapshot_before_model_call(tmp_path, model_server, monkeypatch):
    url, _, requests = model_server
    portfolio = json.loads((SERVICE / "examples/portfolio-1000.json").read_bytes())
    portfolio["as_of"] = (datetime.now(UTC) - timedelta(minutes=5)).isoformat()
    monkeypatch.setattr("sys.stdin", StringIO(json.dumps(portfolio)))
    result = cli(
        tmp_path, "analyze", "--portfolio", "-", "--symbols", "TSLA",
        "--config", model_config(tmp_path, url), "--output", tmp_path / "wallet-analysis",
        TRADINGAGENTS_MODEL_API_KEY="fixture-model-key",
    )
    assert result.returncode == 2
    assert b"wallet portfolio snapshot is stale" in result.stderr
    assert not requests


@pytest.mark.parametrize(
    ("changes", "budget", "requests_expected"),
    [
        ({"evidence_ids": ["unknown"]}, 2, 2),
        ({"notional_usd": "250.00000001"}, 2, 2),
        ({"action": "SELL"}, 2, 2),
        ({"notional_usd": -1}, 2, 2),
        ({}, 1, 1),
    ],
    ids=["invalid_evidence", "exposure_limit_err", "unheld_sell_err", "invalid_amount", "call_budget_err"],
)
def test_analyze_err(tmp_path, model_server, changes, budget, requests_expected):
    result, output, _, requests = analyze(tmp_path, model_server, proposals(**changes), budget=budget)
    assert result.returncode == 2
    assert not output.exists()
    assert len(requests) == requests_expected


def analyze(tmp_path, model_server, allocator_answer, *, budget=2):
    url, answers, requests = model_server
    answers.extend(("Synthetic TSLA issuer report.", json.dumps(allocator_answer)))
    config = model_config(tmp_path, url)
    output = tmp_path / "analysis"
    usage = tmp_path / "usage.json"
    result = cli(
        tmp_path, "analyze", "--portfolio", SERVICE / "examples/portfolio-1000.json",
        "--symbols", "TSLA", "--max-calls", budget, "--config", config,
        "--output", output, "--usage-output", usage,
        TRADINGAGENTS_MODEL_API_KEY="fixture-model-key",
    )
    return result, output, usage, requests


def proposals(**changes):
    return {"intents": [{
        "symbol": "TSLA",
        "action": "BUY",
        "notional_usd": "100.00000001",
        "confidence": 0.8,
        "expected_return_pct": 5.0,
        "horizon": {"min_hours": 1, "max_hours": 24},
        "thesis": ["Fixture issuer report."],
        "invalidation_conditions": ["Reassess after issuer update."],
        "evidence_ids": ["TSLA:market_report"],
        "max_execution_cost_bps": 50,
    } | changes]}
