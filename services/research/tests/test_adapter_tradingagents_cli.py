import hashlib
import json
import sys
from pathlib import Path

import pytest
from service import cli

from tradingbot.adapters import tradingagents_cli as adapter


def _event(seq, kind, **fields):
    return {
        "v": 1,
        "seq": seq,
        "ts": "2026-11-25T00:00:00.000Z",
        "session": "session-1",
        "turn": "t1",
        "event": {"type": kind, **fields},
    }


def _jsonl(*events):
    return "".join(json.dumps(event) + "\n" for event in events).encode()


def _complete(**overrides):
    fields = {
        "answer": "Synthetic report [e1].",
        "usage": {"inputTokens": 12, "outputTokens": 5},
        "durationMs": 25,
    } | overrides
    return _event(3, "turn.completed", **fields)


def _stream(*results):
    return _jsonl(
        _event(0, "session.started", model="fixture", version="1.0.1"),
        _event(1, "turn.started", question="example", mode="auto"),
        _event(2, "session.additive_event"),
        *results,
    )


@pytest.fixture
def pinned_fixture(tmp_path, monkeypatch):
    binary = tmp_path / "tradingagents-fixture"
    binary.write_bytes(b"not a real executable")
    asset = "tradingagents-linux-x64"
    digest = hashlib.sha256(binary.read_bytes()).hexdigest()
    monkeypatch.setattr(adapter, "_platform_asset", lambda: asset)
    monkeypatch.setitem(adapter.BINARY_SHA256, asset, digest)
    return binary, digest


def report(binary, *, model="openai/fixture", **env):
    destination = binary.parent / "report"
    result = cli(
        binary.parent, "upstream-report", "--binary", binary, "--model", model, "--prompt", "example",
        "--output", destination, **env,
    )
    return result, destination


def test_pinned_cli_returns_only_completed_research_with_provenance(pinned_fixture, monkeypatch):
    binary, digest = pinned_fixture
    monkeypatch.setenv("TRADINGAGENTS_BASE_URL", "http://127.0.0.1:8000/v1")
    monkeypatch.setenv("TRADINGAGENTS_MODEL_API_KEY", "selected-fixture-key")
    monkeypatch.setenv("TRADINGAGENTS_MODEL", "unexpected-model")
    monkeypatch.setenv("TAURIC_API_KEY", "unexpected-tauric-key")
    monkeypatch.setenv("OPENAI_API_KEY", "unexpected-openai-key")
    monkeypatch.setenv("TRADINGAGENTS_SYNC", "on")
    source = {"n": 1, "id": "e1", "tool": "price_history", "label": "TSLA", "source": "fixture"}

    def offline_jsonl(args, *, cwd, env):
        staged = Path(args[0])
        assert staged != binary
        assert staged.read_bytes() == binary.read_bytes()
        assert cwd != binary.parent
        assert args[1:4] == ["--json", "--model=openai-compatible/fixture", "--prompt=example"]
        assert "--limit=question.steps=12" in args
        assert "--limit=question.tokens=50000" in args
        assert "--limit=question.time=90s" in args
        assert env["HOME"] != env["TRADINGAGENTS_HOME"]
        assert Path(env["HOME"]).parent == cwd.parent
        assert env["TRADINGAGENTS_NO_UPDATE_CHECK"] == "1"
        assert env["TRADINGAGENTS_SYNC"] == "off"
        assert env["TRADINGAGENTS_BASE_URL"] == "http://127.0.0.1:8000/v1"
        assert env["TRADINGAGENTS_MODEL_API_KEY"] == "selected-fixture-key"
        assert not {"TAURIC_API_KEY", "OPENAI_API_KEY", "TRADINGAGENTS_MODEL"} & env.keys()
        return _stream(_complete(sources=[source], missingCitations=["e2"]))

    monkeypatch.setattr(adapter, "_run_jsonl", offline_jsonl)
    process, destination = report(
        binary, model="openai-compatible/fixture",
        TRADINGAGENTS_BASE_URL="http://127.0.0.1:8000/v1",
        TRADINGAGENTS_MODEL_API_KEY="selected-fixture-key",
        TRADINGAGENTS_MODEL="unexpected-model",
        TRADINGAGENTS_SYNC="on",
    )
    assert process.returncode == 0, process.stderr.decode()
    assert [item.name for item in destination.iterdir()] == ["report.json"]
    result = json.loads((destination / "report.json").read_bytes())
    assert result["report"] == "Synthetic report [e1]."
    assert result["sources"] == [source]
    assert result["missing_citations"] == ["e2"]
    assert result["usage"] == {"inputTokens": 12, "outputTokens": 5}
    assert result["provenance"]["upstream_version"] == "1.0.1"
    assert result["provenance"]["upstream_sha"] == "121265d18d467ac717f7af99cb0d669c15d2e73c"
    assert result["provenance"]["binary_sha256"] == digest
    assert result["provenance"]["model"] == "openai-compatible/fixture"


def test_modified_binary_is_rejected_before_it_can_run(pinned_fixture, monkeypatch):
    binary, _ = pinned_fixture
    binary.write_bytes(b"modified executable")
    monkeypatch.setenv("OPENAI_API_KEY", "fixture-api-key")
    monkeypatch.setattr(adapter, "_run_jsonl", lambda *a, **k: pytest.fail("must verify before launch"))
    result, output = report(binary, OPENAI_API_KEY="fixture-api-key")
    assert result.returncode == 2 and b"SHA-256" in result.stderr
    assert not output.exists()


@pytest.mark.parametrize(
    "stdout",
    [
        b"not JSON",
        _stream(),
        _stream(_complete(answer="  ")),
        _stream(_complete(answer="not valid UTF-8: \ud800")),
        _stream(_complete(usage={"inputTokens": True, "outputTokens": 5})),
        _stream(_complete(sources=[{}])),
        _stream(_complete(), _complete()),
        _stream(_complete() | {"v": 2}),
        _stream(_complete() | {"turn": "t2"}),
        _stream(_complete() | {"parent": "t1.main"}),
        _stream(_event(3, "turn.failed"), _complete() | {"seq": 4}),
    ],
)
def test_incompatible_or_unsuccessful_output_fails_closed(pinned_fixture, monkeypatch, stdout):
    binary, _ = pinned_fixture
    monkeypatch.setenv("OPENAI_API_KEY", "fixture-api-key")
    monkeypatch.setattr(adapter, "_run_jsonl", lambda *a, **k: stdout)
    result, output = report(binary, OPENAI_API_KEY="fixture-api-key")
    assert result.returncode == 2
    assert not output.exists()


def test_model_credentials_are_explicit_and_never_accepted_in_endpoint(pinned_fixture, monkeypatch):
    binary, _ = pinned_fixture
    monkeypatch.setattr(
        adapter, "_run_jsonl", lambda *a, **k: pytest.fail("must validate before launch")
    )
    monkeypatch.delenv("OPENAI_API_KEY", raising=False)
    result, output = report(binary)
    assert result.returncode == 2 and b"OPENAI_API_KEY" in result.stderr
    assert not output.exists()
    result, output = report(
        binary, model="openai-compatible/fixture", TRADINGAGENTS_BASE_URL="https://key@example.com/v1"
    )
    assert result.returncode == 2 and b"TRADINGAGENTS_BASE_URL" in result.stderr
    assert b"https://key" not in result.stderr
    assert not output.exists()


def test_report_echoing_a_model_key_is_not_returned(pinned_fixture, monkeypatch):
    binary, _ = pinned_fixture
    key = "fixture-provider-key"
    monkeypatch.setenv("OPENAI_API_KEY", key)
    monkeypatch.setattr(adapter, "_run_jsonl", lambda *a, **k: _stream(_complete(answer=f"Key: {key}")))
    result, output = report(binary, OPENAI_API_KEY=key)
    assert result.returncode == 2 and b"credential" in result.stderr
    assert key.encode() not in result.stderr
    assert not output.exists()


@pytest.mark.skipif(sys.platform == "win32", reason="the upstream binary targets Linux and macOS")
@pytest.mark.parametrize(
    ("script", "error"),
    [
        ("import time; time.sleep(10)", "timed out"),
        ("print('x' * 10_000)", "output limit"),
        ("import sys; sys.stderr.write('fixture-secret'); sys.exit(3)", "cap"),
    ],
)
def test_subprocess_enforces_limits_and_does_not_expose_stderr(
    tmp_path, monkeypatch, script, error
):
    monkeypatch.setattr(adapter, "_PROCESS_TIMEOUT", 1)
    monkeypatch.setattr(adapter, "_OUTPUT_BYTES", 5000)
    binary = tmp_path / "upstream-fixture"
    binary.write_text(f"#!{sys.executable}\n{script}\n", encoding="utf-8")
    monkeypatch.setattr(adapter, "_platform_asset", lambda: "tradingagents-linux-x64")
    monkeypatch.setitem(adapter.BINARY_SHA256, "tradingagents-linux-x64", hashlib.sha256(binary.read_bytes()).hexdigest())
    result, output = report(binary, OPENAI_API_KEY="fixture-api-key")
    assert result.returncode == 2
    assert error.encode() in result.stderr
    assert b"fixture-secret" not in result.stderr
    assert not output.exists()
