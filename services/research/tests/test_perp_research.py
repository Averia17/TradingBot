import json
import shutil

import pytest
from mocks import model_config
from service import TESTDATA, build_go_command, cli


@pytest.fixture(scope="module")
def perp_screen(tmp_path_factory):
    if shutil.which("go") is None:
        pytest.skip("Go is required to build the service's perp-screen command")
    return build_go_command(tmp_path_factory.mktemp("perp-screen"), "perp-screen")


@pytest.mark.parametrize(
    ("gross_return", "action", "net_return"),
    [(140, "SHORT", 124), (40, "NO_TRADE", 24)],
    ids=["success_short", "insufficient_edge"],
)
def test_perp_research_success(tmp_path, perp_screen, model_server, gross_return, action, net_return):
    proposal = json.loads((TESTDATA / "perp-research-forecast.json").read_bytes())
    proposal["gross_return_bps"] = gross_return
    result, requests = forecast(tmp_path, perp_screen, model_server, proposal)
    assert result.returncode == 0, result.stderr.decode()
    report = json.loads(result.stdout)
    assert report["action"] == action
    assert report["estimated_net_return_bps"] == net_return
    assert report["proposal"] == proposal
    assert len(requests) == 3


def test_perp_research_can_stay_flat_without_estimates(tmp_path, perp_screen, model_server):
    proposal = {
        "option_id": None, "gross_return_bps": None, "review_in_hours": None,
        "thesis": "There is insufficient evidence to enter.", "invalidation_conditions": [], "evidence_ids": [],
    }
    result, _ = forecast(tmp_path, perp_screen, model_server, proposal)
    assert result.returncode == 0, result.stderr.decode()
    report = json.loads(result.stdout)
    assert report["action"] == "NO_TRADE" and report["reason"] == "abstained"
    assert report["proposal"] == proposal


def test_perp_research_rejects_an_entry_without_a_forecast(tmp_path, perp_screen, model_server):
    proposal = json.loads((TESTDATA / "perp-research-forecast.json").read_bytes())
    proposal["gross_return_bps"] = None
    result, requests = forecast(tmp_path, perp_screen, model_server, proposal)
    assert result.returncode == 2
    assert len(requests) == 3


def test_perp_research_invalid_option(tmp_path, perp_screen, model_server):
    proposal = json.loads((TESTDATA / "perp-research-forecast.json").read_bytes())
    proposal["option_id"] = "FIXTURE.TSLA:SHORT:1200:5"
    result, requests = forecast(tmp_path, perp_screen, model_server, proposal)
    assert result.returncode == 2
    assert len(requests) == 3


def test_perp_research_empty_screen(tmp_path, perp_screen, model_server):
    result, requests = forecast(tmp_path, perp_screen, model_server, {}, stale=True)
    assert result.returncode == 0, result.stderr.decode()
    report = json.loads(result.stdout)
    assert report["action"] == "NO_TRADE" and report["reason"] == "no_eligible_options"
    assert report["llm_calls"] == 0
    assert requests == []


def test_perp_research_rejects_synthetic_study_before_model(tmp_path, perp_screen, model_server):
    result, requests = forecast(tmp_path, perp_screen, model_server, {}, source_mode="synthetic_fixture")
    assert result.returncode == 2
    assert requests == []


def forecast(tmp_path, perp_screen, model_server, proposal, *, stale=False, source_mode="observed_market"):
    url, answers, requests = model_server
    answers.extend(("Synthetic NVDA report.", "Synthetic TSLA report.", json.dumps({"proposal": proposal})))
    document = json.loads((TESTDATA / "valid-perp-research-study.json").read_bytes())
    document["source_mode"] = source_mode
    if stale:
        document["as_of"] = "2026-10-05T14:37:00Z"
    study = tmp_path / "study.json"
    study.write_text(json.dumps(document), encoding="utf-8")
    config = model_config(tmp_path, url)
    result = cli(
        tmp_path, "perp-research", "--study", study, "--screen-binary", perp_screen,
        "--config", config, "--max-calls", 3, TRADINGAGENTS_MODEL_API_KEY="fixture-model-key",
    )
    return result, requests
