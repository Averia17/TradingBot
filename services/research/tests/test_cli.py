import json

import pytest
from service import SERVICE, TESTDATA, cli


@pytest.mark.parametrize("command", ["demo", "probe-engine"])
def test_fixture_commands_are_unavailable(tmp_path, command):
    result = cli(tmp_path, command)
    assert result.returncode == 2
    assert b"invalid choice" in result.stderr
    assert not result.stdout
    assert not list(tmp_path.iterdir())


def test_schema_success(tmp_path):
    output = tmp_path / "schema.json"
    result = cli(tmp_path, "schema", "--output", output)
    assert result.returncode == 0, result.stderr.decode()
    schema = json.loads(output.read_bytes())
    assert schema["additionalProperties"] is False
    assert schema["properties"]["execution_mode"]["const"] == "research"
    money = schema["$defs"]["TradeIntent"]["properties"]["notional_usd"]
    assert money["type"] == "string"
    assert "pattern" in money


@pytest.mark.parametrize(
    "change",
    [{"cash_usd": "-1"}, {"cash_usd": 1000}, {"reserved_cash_usd": "1001"},
     {"as_of": "2026-10-04T00:00:00"}, {"unknown": 1}],
    ids=["negative_cash", "numeric_cash", "excess_reserve", "naive_time", "unknown_field"],
)
def test_analyze_invalid_portfolio(tmp_path, change):
    portfolio = tmp_path / "portfolio.json"
    original = json.loads((TESTDATA / "portfolio-1000.json").read_bytes())
    portfolio.write_text(json.dumps(original | change), encoding="utf-8")
    output = tmp_path / "run"
    result = cli(tmp_path, "analyze", "--portfolio", portfolio, "--symbols", "TSLA", "--output", output)
    assert result.returncode == 2
    assert not output.exists()


def test_doctor_success(tmp_path):
    result = cli(tmp_path, "doctor")
    assert result.returncode == 0, result.stderr.decode()
    components = json.loads(result.stdout)
    expected = json.loads((SERVICE / "tradingbot/tradingagents_worker_lock.json").read_bytes())
    adapter = components["tradingagents_adapter"]
    assert adapter["compatible"] is True
    assert adapter["version"] == components["tradingagents"] == expected["ref"].removeprefix("v")
    assert adapter["source_commit"] == expected["source_commit"]
