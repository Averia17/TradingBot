import hashlib
import json
import shutil

import pytest
from mocks import model_config
from service import SERVICE, TESTDATA, build_go_command, cli


@pytest.fixture(scope="module")
def equity_route(tmp_path_factory):
    if shutil.which("go") is None:
        pytest.skip("Go is required to build the service's equity-route command")
    return build_go_command(tmp_path_factory.mktemp("equity-route"), "equity-route")


def test_equity_theses_success(tmp_path, model_server, equity_route):
    result, output, requests = forecast(tmp_path, model_server, equity_route)
    assert result.returncode == 0, result.stderr.decode()
    summary = json.loads(result.stdout)
    assert summary["llm_calls"] == 1
    assert "short_signal" not in summary
    (thesis,) = json.loads(output.read_bytes())["theses"]
    assert thesis["expected_price_return_bps"] == -250
    (request,) = requests
    prompt = next(item["content"] for item in request["messages"] if item["role"] == "user")
    evidence = json.loads(prompt)["reports"]["market_report"]
    assert thesis["evidence_sha256"] == [hashlib.sha256(evidence.encode()).hexdigest()]
    assert not {"evidence_keys", "notional_usd", "leverage", "action"}.intersection(thesis)


def test_equity_theses_recommends_short(tmp_path, model_server, equity_route):
    result, output, requests = forecast(tmp_path, model_server, equity_route, recommend_route=True)
    assert result.returncode == 0, result.stderr.decode()
    summary = json.loads(result.stdout)
    assert summary["llm_calls"] == len(requests) == 1
    assert summary["route_action"] == "PERP_SHORT"
    signal = summary["short_signal"]
    assert signal["schema_version"] == "0.1"
    assert signal["execution_mode"] == "research"
    assert signal["source_mode"] == "observed_market"
    assert signal["action"] == "OPEN_SHORT"
    assert signal["symbol"] == "NVDA"
    assert signal["security_id"] == "fixture-nvda"
    assert signal["market_id"] == "fixture-perp-nvda"
    assert signal["notional_usd"] == "500"
    assert signal["leverage"] == 1
    assert signal["horizon_hours"] == 4
    assert signal["conservative_net_return_bps"] > 0
    assert signal["account_snapshot_id"] == "fixture-1"
    assert signal["policy_version"] == "fixture-policy-1"
    assert signal["observation_sha256"] == "b" * 64
    assert "liquidation" not in signal
    assert signal["study_sha256"] == summary["study_sha256"]
    assert signal["archive_snapshot_sha256"] == summary["archive_snapshot_sha256"]
    assert signal["theses_sha256"] == hashlib.sha256(output.read_bytes()).hexdigest()
    (thesis,) = json.loads(output.read_bytes())["theses"]
    assert signal["expected_price_return_bps"] == thesis["expected_price_return_bps"] == -250
    assert signal["review_in_hours"] == thesis["review_in_hours"] == 2
    assert signal["invalidation_conditions"] == thesis["invalidation_conditions"]
    assert signal["evidence_sha256"] == thesis["evidence_sha256"]


@pytest.mark.parametrize(
    "available_collateral,leverage,posted_collateral,liquidation_mark,distance_bps",
    [("800", 1, "500", "189.64761904", 8964), ("300", 2, "250", "142.02857142", 4202)],
    ids=["full_collateral", "lower_leverage_needs_more_collateral"],
)
def test_equity_theses_recommends_hyperliquid_short_with_liquidation(
    tmp_path, model_server, equity_route,
    available_collateral, leverage, posted_collateral, liquidation_mark, distance_bps,
):
    observed = json.loads((TESTDATA / "equity-route-study.json").read_bytes())
    observed["schema_version"] = "0.2"
    observed["account"]["perp_collateral_usd"] = available_collateral
    security = observed["securities"][0]
    security["sizes"] = security["sizes"][:1]
    security["sizes"][0]["spot"] = None
    perp = security["sizes"][0]["perp"]
    perp["observation"]["market_id"] = "xyz:NVDA"
    perp["long"] = None
    perp["hyperliquid_liquidation"] = {
        "entry_price_usd": "100", "mark_price_usd": "100", "quantity": "5",
        "size_decimals": 3,
    }
    observed["normalization_input_sha256"] = "d" * 64
    observed["hyperliquid_inputs"] = {
        "market_observation_sha256": perp["observation"]["observation_sha256"],
        "market_observed_at": perp["observation"]["observed_at"],
        "market_available_at": perp["observation"]["available_at"],
        "account_source": "owner_supplied_phantom_account",
        "account_snapshot_sha256": "e" * 64,
        "account_observed_at": "2026-11-18T14:34:50Z",
    }
    study = tmp_path / "study.json"
    study.write_text(json.dumps(observed), encoding="utf-8")
    result, output, requests = forecast(
        tmp_path, model_server, equity_route, recommend_route=True, study=study,
    )
    assert result.returncode == 0, result.stderr.decode()
    summary = json.loads(result.stdout)
    assert summary["llm_calls"] == len(requests) == 1
    signal = summary["short_signal"]
    assert signal["action"] == "OPEN_SHORT"
    assert signal["schema_version"] == "0.2"
    assert signal["market_id"] == "xyz:NVDA"
    assert signal["leverage"] == leverage
    assert signal["hyperliquid_inputs"] == observed["hyperliquid_inputs"]
    assert signal["liquidation"] == {
        "model": "hyperliquid_isolated_usdc_v1",
        "entry_price_usd": "100",
        "mark_price_usd": "100",
        "quantity": "5",
        "size_decimals": 3,
        "estimated_liquidation_mark_usd": liquidation_mark,
        "posted_collateral_usdc": posted_collateral,
        "stress_cost_usdc": "4.35",
        "distance_from_mark_bps": distance_bps,
    }
    (thesis,) = json.loads(output.read_bytes())["theses"]
    assert "liquidation" not in thesis


def test_equity_theses_abstains_when_bearish_forecast_does_not_cover_costs(
    tmp_path, model_server, equity_route,
):
    result, output, requests = forecast(
        tmp_path, model_server, equity_route, recommend_route=True, expected_price_return_bps=-40,
    )
    assert result.returncode == 0, result.stderr.decode()
    summary = json.loads(result.stdout)
    assert summary["route_action"] == "NO_TRADE"
    assert summary["short_signal"] is None
    assert summary["llm_calls"] == len(requests) == 1
    (thesis,) = json.loads(output.read_bytes())["theses"]
    assert thesis["expected_price_return_bps"] == -40


def test_equity_theses_recommends_closing_a_held_long_without_a_short(
    tmp_path, model_server, equity_route,
):
    observed = json.loads((TESTDATA / "equity-route-study.json").read_bytes())
    observed["securities"][0]["held_spot"] = {
        "market_id": "fixture-spot-nvda", "notional_usd": "500",
    }
    study = tmp_path / "study.json"
    study.write_text(json.dumps(observed), encoding="utf-8")
    result, _, requests = forecast(
        tmp_path, model_server, equity_route, recommend_route=True, study=study,
    )
    assert result.returncode == 0, result.stderr.decode()
    summary = json.loads(result.stdout)
    assert summary["route_action"] == "SPOT_CLOSE"
    assert summary["short_signal"] is None
    assert summary["llm_calls"] == len(requests) == 1


def test_equity_short_signal_schema(tmp_path):
    output = tmp_path / "short-signal.schema.json"
    result = cli(tmp_path, "schema", "--document", "short-signal", "--output", output)
    assert result.returncode == 0, result.stderr.decode()
    schema = json.loads(output.read_bytes())
    assert schema["additionalProperties"] is False
    assert schema["properties"]["action"]["const"] == "OPEN_SHORT"
    assert schema["properties"]["source_mode"]["const"] == "observed_market"
    assert schema["properties"]["expected_price_return_bps"]["exclusiveMaximum"] == 0
    assert schema["properties"]["notional_usd"]["type"] == "string"
    liquidation = schema["$defs"]["ShortLiquidation"]
    assert liquidation["properties"]["model"]["const"] == "hyperliquid_isolated_usdc_v1"
    assert liquidation["properties"]["estimated_liquidation_mark_usd"]["type"] == "string"
    assert "liquidation" not in schema["required"]
    assert schema["if"]["properties"]["schema_version"]["const"] == "0.2"
    assert schema["then"]["required"] == ["liquidation", "hyperliquid_inputs"]


@pytest.mark.parametrize(
    "change",
    [
        {"review_in_hours": 5},
        {"evidence_keys": ["unknown_report"]},
        {"evidence_keys": ["market_report", "market_report"]},
        {"thesis": " "},
    ],
    ids=["invalid_review", "unknown_evidence", "duplicate_evidence", "empty_thesis"],
)
def test_equity_theses_err(tmp_path, model_server, equity_route, change):
    result, output, requests = forecast(tmp_path, model_server, equity_route, **change)
    assert result.returncode == 2
    assert not output.exists()
    assert len(requests) == 1


def forecast(
    tmp_path, model_server, equity_route, *,
    recommend_route=False, study=TESTDATA / "equity-route-study.json", **change,
):
    url, answers, requests = model_server
    response = {
        "expected_price_return_bps": -250,
        "uncertainty_bps": 31,
        "review_in_hours": 2,
        "thesis": "Fixture thesis",
        "invalidation_conditions": ["Fixture invalidation"],
        "evidence_keys": ["market_report"],
    } | change
    answers.append(json.dumps(response))

    examples = SERVICE / "examples/selection"
    registry = (examples / "identity-registry.json").read_bytes()
    (tmp_path / "registry.json").write_bytes(registry)
    archive = json.loads((examples / "identity-market.json").read_bytes())
    archive["source_mode"] = "local_archive"
    market = next(row for row in archive["records"] if row["symbol"] == "NVDA" and row["kind"] == "bar")
    archive["records"].extend(
        market | {
            "kind": kind, "record_id": f"fixture-nvda-{kind}",
            "payload": {"security_id": "fixture-nvda", "headline": f"Fixture NVDA {kind}"},
        }
        for kind in ("filing", "news")
    )
    archive_bytes = json.dumps(archive).encode()
    (tmp_path / "archive.json").write_bytes(archive_bytes)
    output = tmp_path / "theses.json"
    result = cli(
        tmp_path, "equity-theses", "--route-binary", equity_route,
        "--study", study,
        "--archive-root", tmp_path, "--data-manifest-ref", "archive.json",
        "--data-manifest-sha256", hashlib.sha256(archive_bytes).hexdigest(),
        "--identity-registry-ref", "registry.json",
        "--identity-registry-sha256", hashlib.sha256(registry).hexdigest(),
        "--config", model_config(tmp_path, url), "--output", output,
        *(("--recommend-route",) if recommend_route else ()),
        TRADINGAGENTS_MODEL_API_KEY="fixture-model-key",
    )
    return result, output, requests
