import json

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
