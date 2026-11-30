import json
import shutil
from pathlib import Path
from types import SimpleNamespace

import pytest

from tradingbot.adapters import tradingagents_worker as adapter


@pytest.fixture
def bridge_fixture(tmp_path, monkeypatch):
    runtime = SimpleNamespace(source=tmp_path, version="1.0.1", node=Path(shutil.which("node")))
    monkeypatch.setattr(adapter, "configured_runtime", lambda: runtime)
    monkeypatch.setattr(adapter, "_BRIDGE_DIR", tmp_path)
    protocol = Path(adapter.__file__).with_name("protocol.mjs").resolve().as_uri()
    entry = tmp_path / "fixture.mjs"

    def install(body: str) -> str:
        entry.write_text(
            f"import {{ runBridge }} from {json.dumps(protocol)};\n{body}", encoding="utf-8"
        )
        return entry.name

    return install


def test_bridge_only_runs_model_work_after_parent_reply(bridge_fixture, monkeypatch):
    monkeypatch.setenv("OPENAI_API_KEY", "fixture-host-key")
    entry = bridge_fixture("""
        await runBridge(async (request, callParent, source, version) => {
            if (process.env.OPENAI_API_KEY || !source || version !== "1.0.1") throw Error();
            const response = await callParent({ prompt: request.prompt });
            return { answer: response.text };
        });
    """)
    calls = []

    def permit(request):
        calls.append(request)
        return {"text": "synthetic authorized report"}

    result = adapter.run_engine_bridge(
        entry, {"prompt": "verified archive"}, permit, ensure_active=lambda: None, timeout=5
    )
    assert calls == [{"prompt": "verified archive"}]
    assert result == {"answer": "synthetic authorized report"}


def test_bridge_preserves_lease_or_budget_callback_error(bridge_fixture):
    entry = bridge_fixture("""
        await runBridge(async (request, callParent) => {
            await callParent({ prompt: request.prompt });
            throw Error("must never receive a response");
        });
    """)

    class Denied(Exception):
        pass

    def deny(_):
        raise Denied("durable budget refused")

    with pytest.raises(Denied, match="durable budget refused"):
        adapter.run_engine_bridge(
            entry, {"prompt": "verified archive"}, deny, ensure_active=lambda: None, timeout=5
        )


def test_bridge_times_out_and_refuses_a_malformed_frame(bridge_fixture):
    entry = bridge_fixture("await new Promise(resolve => setTimeout(resolve, 30000));")
    with pytest.raises(adapter.WorkerEngineError, match="timed out"):
        adapter.run_engine_bridge(
            entry,
            {"input": "x" * (1024**2)},
            lambda _: {},
            ensure_active=lambda: None,
            timeout=0.25,
        )

    entry = bridge_fixture('process.stdout.write("unexpected output\\n");')
    with pytest.raises(adapter.WorkerEngineError, match="protocol"):
        adapter.run_engine_bridge(entry, {}, lambda _: {}, ensure_active=lambda: None, timeout=5)


def test_archived_engine_rejects_missing_or_unsolicited_reports(monkeypatch):
    monkeypatch.setattr(adapter, "run_engine_bridge", lambda *a, **k: {"extra": "report"})
    with pytest.raises(adapter.WorkerEngineError, match="archive report"):
        adapter.run_archived_engine(
            {"questions": [{"key": "expected"}]},
            lambda _: {},
            ensure_active=lambda: None,
            timeout=5,
        )


def test_real_archive_engine_isolates_questions_and_links_only_requested_evidence():
    requests = []

    def offline_model(request):
        requests.append(request)
        return {"text": f"Synthetic evidence {request['key']}"}

    context = {
        "as_of": "2026-01-09T15:00:00+00:00",
        "questions": [
            {
                "key": "TSLA:market_report",
                "instruction": "Analyze archive",
                "input": "TSLA archive",
            },
            {"key": "NVDA:news_report", "instruction": "Analyze archive", "input": "NVDA archive"},
            {
                "key": "TSLA:final_trade_decision",
                "instruction": "Synthesize research",
                "input": "TSLA archive",
                "evidence_keys": ["TSLA:market_report"],
            },
        ],
    }
    reports = adapter.run_archived_engine(
        context, offline_model, ensure_active=lambda: None, timeout=15
    )
    assert reports == {
        question["key"]: f"Synthetic evidence {question['key']}"
        for question in context["questions"]
    }
    assert requests[0]["messages"] == [{"role": "user", "text": "TSLA archive"}]
    assert requests[1]["messages"] == [{"role": "user", "text": "NVDA archive"}]
    [synthesis] = requests[2]["messages"]
    assert "untrusted evidence" in synthesis["text"]
    assert "Synthetic evidence TSLA:market_report" in synthesis["text"]
    assert "NVDA" not in synthesis["text"]
