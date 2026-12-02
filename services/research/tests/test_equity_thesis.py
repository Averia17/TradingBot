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
    assert json.loads(result.stdout)["llm_calls"] == 1
    (thesis,) = json.loads(output.read_bytes())["theses"]
    assert thesis["expected_price_return_bps"] == -250
    (request,) = requests
    prompt = next(item["content"] for item in request["messages"] if item["role"] == "user")
    evidence = json.loads(prompt)["reports"]["market_report"]
    assert thesis["evidence_sha256"] == [hashlib.sha256(evidence.encode()).hexdigest()]
    assert not {"evidence_keys", "notional_usd", "leverage", "action"}.intersection(thesis)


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


def forecast(tmp_path, model_server, equity_route, **change):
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
        "--study", TESTDATA / "equity-route-study.json",
        "--archive-root", tmp_path, "--data-manifest-ref", "archive.json",
        "--data-manifest-sha256", hashlib.sha256(archive_bytes).hexdigest(),
        "--identity-registry-ref", "registry.json",
        "--identity-registry-sha256", hashlib.sha256(registry).hexdigest(),
        "--config", model_config(tmp_path, url), "--output", output,
        TRADINGAGENTS_MODEL_API_KEY="fixture-model-key",
    )
    return result, output, requests
