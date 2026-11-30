import hashlib
import json
import sys
from pathlib import Path

import pytest

from tradingbot.adapters import tradingagents_cli as cli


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
    monkeypatch.setattr(cli, "_platform_asset", lambda: asset)
    monkeypatch.setitem(cli.BINARY_SHA256, asset, digest)
    return binary, digest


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

    monkeypatch.setattr(cli, "_run_jsonl", offline_jsonl)
    result = cli.run_report(binary, model="openai-compatible/fixture", prompt="example")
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
    monkeypatch.setattr(cli, "_run_jsonl", lambda *a, **k: pytest.fail("must verify before launch"))
    with pytest.raises(cli.TradingAgentsCLIError, match="SHA-256"):
        cli.run_report(binary, model="openai/fixture", prompt="example")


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
    monkeypatch.setattr(cli, "_run_jsonl", lambda *a, **k: stdout)
    with pytest.raises(cli.TradingAgentsCLIError):
        cli.run_report(binary, model="openai/fixture", prompt="example")


def test_model_credentials_are_explicit_and_never_accepted_in_endpoint(pinned_fixture, monkeypatch):
    binary, _ = pinned_fixture
    monkeypatch.setattr(
        cli, "_run_jsonl", lambda *a, **k: pytest.fail("must validate before launch")
    )
    monkeypatch.delenv("OPENAI_API_KEY", raising=False)
    with pytest.raises(cli.TradingAgentsCLIError, match="OPENAI_API_KEY"):
        cli.run_report(binary, model="openai/fixture", prompt="example")
    monkeypatch.setenv("TRADINGAGENTS_BASE_URL", "https://key@example.com/v1")
    with pytest.raises(cli.TradingAgentsCLIError, match="TRADINGAGENTS_BASE_URL") as caught:
        cli.run_report(binary, model="openai-compatible/fixture", prompt="example")
    assert "https://key" not in str(caught.value)


def test_report_echoing_a_model_key_is_not_returned(pinned_fixture, monkeypatch):
    binary, _ = pinned_fixture
    key = "fixture-provider-key"
    monkeypatch.setenv("OPENAI_API_KEY", key)
    monkeypatch.setattr(cli, "_run_jsonl", lambda *a, **k: _stream(_complete(answer=f"Key: {key}")))
    with pytest.raises(cli.TradingAgentsCLIError, match="credential") as caught:
        cli.run_report(binary, model="openai/fixture", prompt="example")
    assert key not in str(caught.value)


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
    monkeypatch.setattr(cli, "_PROCESS_TIMEOUT", 1)
    monkeypatch.setattr(cli, "_OUTPUT_BYTES", 5000)
    with pytest.raises(cli.TradingAgentsCLIError, match=error) as caught:
        cli._run_jsonl([sys.executable, "-c", script], cwd=tmp_path, env={})
    assert "fixture-secret" not in str(caught.value)
