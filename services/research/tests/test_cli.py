import json
from pathlib import Path
from types import SimpleNamespace

from tradingbot.cli import main


def test_offline_demo_writes_json_schema_evidence_and_research_only_intents(tmp_path):
    output = tmp_path / "demo"
    assert main(["demo", "--output", str(output)]) == 0
    result = json.loads((output / "intents.json").read_text(encoding="utf-8"))
    metadata = json.loads((output / "metadata.json").read_text(encoding="utf-8"))
    assert result["execution_mode"] == "research"
    assert {i["symbol"] for i in result["intents"]} == {"TSLA", "NVDA"}
    assert all(i["action"] == "HOLD" and i["notional_usd"] == "0" for i in result["intents"])
    assert metadata["source_mode"] == "synthetic_fixture"
    assert metadata["llm_calls"] == 0
    assert (output / "reports.json").exists()


def test_demo_matches_the_shared_synthetic_result_fixture(tmp_path):
    output = tmp_path / "demo"
    assert main(["demo", "--output", str(output)]) == 0

    contracts = Path(__file__).resolve().parents[3] / "contracts"
    fixture = json.loads((contracts / "valid-result-request.json").read_text(encoding="utf-8"))
    batch = json.loads((output / "intents.json").read_text(encoding="utf-8"))
    assert fixture["batch"] == json.loads((contracts / "valid-batch.json").read_text(encoding="utf-8"))
    assert fixture["batch"]["evidence_hashes"] == batch["evidence_hashes"]
    assert fixture["reports"] == json.loads((output / "reports.json").read_text(encoding="utf-8"))
    assert fixture["metadata"] == json.loads((output / "metadata.json").read_text(encoding="utf-8"))


def test_completed_run_is_not_overwritten(tmp_path):
    output = tmp_path / "run"
    main(["demo", "--output", str(output)])
    before = (output / "intents.json").read_bytes()
    assert main(["demo", "--output", str(output)]) == 2
    assert (output / "intents.json").read_bytes() == before


def test_upstream_report_refuses_an_existing_output_before_running(monkeypatch, tmp_path):
    from tradingbot.adapters import tradingagents_cli

    def run_report(*args, **kwargs):
        raise AssertionError("existing output must be refused before invoking the adapter")

    monkeypatch.setattr(tradingagents_cli, "run_report", run_report)
    output = tmp_path / "existing"
    output.mkdir()
    report = output / "report.json"
    report.write_text("previous report", encoding="utf-8")
    assert main([
        "upstream-report", "--output", str(output), "--binary", str(tmp_path / "missing"),
        "--model", "openai/gpt-test", "--prompt", "Summarize public market data",
    ]) == 2
    assert report.read_text(encoding="utf-8") == "previous report"


def test_upstream_report_writes_only_the_completed_report(monkeypatch, tmp_path, capsys):
    from tradingbot.adapters import tradingagents_cli

    output = tmp_path / "run"
    binary = tmp_path / "tradingagents"
    report = {"report": "A standalone report", "provenance": {"upstream_version": "1.0.1"}}

    def run_report(path, *, model, prompt):
        assert path == binary
        assert model == "openai/gpt-test"
        assert prompt == "Summarize public market data"
        return report

    monkeypatch.setattr(tradingagents_cli, "run_report", run_report)
    assert main([
        "upstream-report", "--output", str(output), "--binary", str(binary),
        "--model", "openai/gpt-test", "--prompt", "Summarize public market data",
    ]) == 0
    assert list(output.iterdir()) == [output / "report.json"]
    assert json.loads((output / "report.json").read_text(encoding="utf-8")) == report
    assert json.loads(capsys.readouterr().out) == {"report": str(output / "report.json")}


def test_upstream_report_leaves_no_artifact_on_failure(monkeypatch, tmp_path, capsys):
    from tradingbot.adapters import tradingagents_cli

    def run_report(*args, **kwargs):
        raise tradingagents_cli.TradingAgentsCLIError("unsupported binary digest")

    monkeypatch.setattr(tradingagents_cli, "run_report", run_report)
    output = tmp_path / "run"
    assert main([
        "upstream-report", "--output", str(output), "--binary", str(tmp_path / "missing"),
        "--model", "openai/gpt-test", "--prompt", "Summarize public market data",
    ]) == 2
    assert list(tmp_path.iterdir()) == []
    assert "unsupported binary digest" in capsys.readouterr().err


def test_schema_export_uses_same_contract_as_adapter(tmp_path):
    output = tmp_path / "intent.schema.json"
    assert main(["schema", "--output", str(output)]) == 0
    schema = json.loads(output.read_text(encoding="utf-8"))
    assert schema["additionalProperties"] is False
    assert schema["properties"]["execution_mode"]["const"] == "research"
    money = schema["$defs"]["TradeIntent"]["properties"]["notional_usd"]
    assert money["type"] == "string"
    assert "pattern" in money


def test_invalid_portfolio_fails_before_provider_or_market_call(tmp_path):
    book = tmp_path / "bad.json"
    book.write_text('{"cash_usd": "-1"}', encoding="utf-8")
    assert (
        main(
            [
                "analyze",
                "--portfolio",
                str(book),
                "--symbols",
                "TSLA",
                "--output",
                str(tmp_path / "run"),
            ]
        )
        == 2
    )
    assert not (tmp_path / "run").exists()


def test_doctor_exposes_actual_adapter_compatibility(capsys):
    assert main(["doctor"]) == 0
    components = json.loads(capsys.readouterr().out)
    assert components["tradingagents_adapter"]["compatible"] is True
    assert components["tradingagents"] == "1.0.1"


def test_doctor_identifies_an_incompatible_upstream_without_sensitive_config(monkeypatch, capsys):
    from tradingbot.adapters import tradingagents

    def incompatible():
        raise tradingagents.UpstreamCompatibilityError("TradingAgents propagate/portfolio changed")

    monkeypatch.setattr(tradingagents, "check_compatibility", incompatible)
    assert main(["doctor", "--legacy-python"]) == 2
    assert "propagate/portfolio changed" in capsys.readouterr().err


def test_provider_login_uses_worker_runtime_and_existing_auth_directory(monkeypatch, tmp_path):
    from tradingbot import cli
    from tradingbot.adapters import tradingagents_worker

    source = tmp_path / "trading-agents-worker"
    binary = tmp_path / "node"
    auth_home = tmp_path / "auth"
    monkeypatch.setenv("TRADINGAGENTS_HOME", str(auth_home))
    monkeypatch.setenv("OPENAI_API_KEY", "unrelated-fixture-key")
    monkeypatch.setattr(
        tradingagents_worker, "configured_runtime", lambda: SimpleNamespace(node=binary, source=source)
    )

    def run(command, *, check, env):
        assert command == [str(binary), str(source / "dist/cli/main.js"), "login", "chatgpt"]
        assert not check
        assert env["TRADINGAGENTS_HOME"] == str(auth_home)
        assert "OPENAI_API_KEY" not in env
        return SimpleNamespace(returncode=0)

    monkeypatch.setattr(cli.subprocess, "run", run)
    assert main(["provider-login"]) == 0


def test_worker_cli_passes_explicit_archive_root(monkeypatch, tmp_path):
    from tradingbot import worker

    calls = []

    def run_worker(*args, **kwargs):
        calls.append(kwargs["archive_root"])

    monkeypatch.setattr(worker, "run_worker", run_worker)
    assert main(["worker", "--archive-root", str(tmp_path)]) == 0
    assert calls == [tmp_path]
