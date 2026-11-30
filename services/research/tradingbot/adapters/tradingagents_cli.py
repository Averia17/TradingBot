"""Run the separately pinned TradingAgents CLI and read its headless report."""

import hashlib
import json
import os
import platform
import re
import selectors
import stat
import subprocess
import sys
from importlib.resources import files
from pathlib import Path
from tempfile import TemporaryDirectory
from time import monotonic
from urllib.parse import urlsplit

_RELEASE = json.loads(files(__package__).joinpath("tradingagents_cli_lock.json").read_text("utf-8"))
VERSION = _RELEASE["version"]
SOURCE_COMMIT = _RELEASE["source_commit"]
BINARY_SHA256 = _RELEASE["binary_sha256"]
_EVENT_VERSION = 1
_PROCESS_TIMEOUT = 100
_PROMPT_BYTES = 16_384
_OUTPUT_BYTES = 8 * 1024**2
_BINARY_BYTES = 150 * 1024**2
_LIMITS = (
    "question.time=90s",
    "question.steps=12",
    "question.tokens=50000",
    "subagentsPerQuestion=4",
    "output.stepTokens=4096",
    "output.finalTokens=4096",
)
_PROVIDER_KEYS = {
    "tauric": ("TAURIC_API_KEY",),
    "openai": ("OPENAI_API_KEY",),
    "anthropic": ("ANTHROPIC_API_KEY",),
    "google": ("GEMINI_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "GOOGLE_API_KEY"),
    "deepseek": ("DEEPSEEK_API_KEY",),
    "openrouter": ("OPENROUTER_API_KEY",),
}
_REQUIRED_USAGE = ("inputTokens", "outputTokens")
_OPTIONAL_USAGE = ("reasoningTokens", "cacheReadTokens", "cacheWriteTokens")
_SOURCE_TEXT = ("id", "tool", "label", "source")
_OPTIONAL_SOURCE_TEXT = ("subject", "asOf")


class TradingAgentsCLIError(RuntimeError):
    """A pinned TradingAgents CLI could not produce a complete research report."""


def _platform_asset() -> str:
    cpu = {"x86_64": "x64", "amd64": "x64", "arm64": "arm64", "aarch64": "arm64"}.get(
        platform.machine().lower()
    )
    asset = f"tradingagents-{sys.platform}-{cpu}"
    if asset not in BINARY_SHA256:
        raise TradingAgentsCLIError("TradingAgents CLI requires Linux or macOS on x64 or arm64")
    return asset


def _stage_binary(source: Path, staged: Path, expected_digest: str) -> None:
    # Execute a private copy so a path replacement after verification cannot change the image.
    digest = hashlib.sha256()
    size = 0
    fd = os.open(source, os.O_RDONLY | getattr(os, "O_NONBLOCK", 0) | getattr(os, "O_BINARY", 0))
    with os.fdopen(fd, "rb") as candidate, staged.open("xb") as target:
        info = os.fstat(candidate.fileno())
        if not stat.S_ISREG(info.st_mode) or info.st_size > _BINARY_BYTES:
            raise TradingAgentsCLIError("TradingAgents CLI binary must be a bounded regular file")
        while chunk := candidate.read(1024**2):
            size += len(chunk)
            if size > _BINARY_BYTES:
                raise TradingAgentsCLIError("TradingAgents CLI binary exceeded its size limit")
            digest.update(chunk)
            target.write(chunk)
    if digest.hexdigest() != expected_digest:
        raise TradingAgentsCLIError(
            f"TradingAgents CLI binary SHA-256 differs from the {VERSION} pin"
        )
    staged.chmod(0o700)


def _model_environment(model: str) -> dict[str, str]:
    provider, _, model_id = model.partition("/")
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._:/@+\-]{0,199}", model_id):
        raise TradingAgentsCLIError("TradingAgents CLI model must be specified as provider/model")
    if provider == "openai-compatible":
        endpoint = os.environ.get("TRADINGAGENTS_BASE_URL", "").strip()
        try:
            parsed = urlsplit(endpoint)
            valid = (
                parsed.hostname
                and (
                    parsed.scheme == "https"
                    or (
                        parsed.scheme == "http"
                        and parsed.hostname in {"localhost", "127.0.0.1", "::1"}
                    )
                )
                and parsed.username is None
                and parsed.password is None
                and not (parsed.query or parsed.fragment)
                and (parsed.port is None or parsed.port > 0)
                and not any(char.isspace() or char == "\\" for char in endpoint)
            )
        except ValueError:
            valid = False
        if not valid:
            raise TradingAgentsCLIError(
                "TRADINGAGENTS_BASE_URL must be an HTTPS or loopback HTTP URL without credentials, "
                "query or fragment"
            )
        env = {"TRADINGAGENTS_BASE_URL": endpoint}
        if key := os.environ.get("TRADINGAGENTS_MODEL_API_KEY", "").strip():
            env["TRADINGAGENTS_MODEL_API_KEY"] = key
        return env
    if provider not in _PROVIDER_KEYS:
        raise TradingAgentsCLIError("TradingAgents CLI model provider is unsupported")
    for name in _PROVIDER_KEYS[provider]:
        if key := os.environ.get(name, "").strip():
            return {name: key}
    raise TradingAgentsCLIError(f"Set {_PROVIDER_KEYS[provider][0]} for the selected provider")


def _run_jsonl(args: list[str], *, cwd: Path, env: dict[str, str]) -> bytes:
    deadline = monotonic() + _PROCESS_TIMEOUT
    output = bytearray()
    with subprocess.Popen(
        args,
        cwd=cwd,
        env=env,
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
    ) as process:
        try:
            with selectors.DefaultSelector() as selector:
                assert process.stdout is not None
                selector.register(process.stdout, selectors.EVENT_READ)
                while True:
                    remaining = deadline - monotonic()
                    if remaining <= 0 or not selector.select(remaining):
                        raise TradingAgentsCLIError("TradingAgents CLI timed out")
                    chunk = os.read(process.stdout.fileno(), 65_536)
                    if not chunk:
                        break
                    if len(output) + len(chunk) > _OUTPUT_BYTES:
                        raise TradingAgentsCLIError("TradingAgents CLI exceeded its output limit")
                    output.extend(chunk)
            code = process.wait(timeout=max(0, deadline - monotonic()))
        except subprocess.TimeoutExpired:
            raise TradingAgentsCLIError("TradingAgents CLI timed out") from None
        finally:
            if process.poll() is None:
                process.kill()
    if code != 0:
        reasons = {
            1: "research failed",
            2: "configuration rejected",
            3: "research reached a cap",
            130: "research cancelled",
        }
        raise TradingAgentsCLIError(
            f"TradingAgents CLI did not complete: {reasons.get(code, 'unexpected exit')} ({code})"
        )
    return bytes(output)


def _invalid_stream() -> TradingAgentsCLIError:
    return TradingAgentsCLIError("TradingAgents CLI returned incompatible or incomplete JSONL")


def _report_fields(event: dict) -> dict:
    answer, usage, duration = (event.get(field) for field in ("answer", "usage", "durationMs"))
    if (
        not isinstance(answer, str)
        or not answer.strip()
        or not isinstance(usage, dict)
        or not set(_REQUIRED_USAGE).issubset(usage)
        or type(duration) not in (int, float)
        or not 0 <= duration < 2**53
    ):
        raise _invalid_stream()
    counts = {
        field: usage[field] for field in (*_REQUIRED_USAGE, *_OPTIONAL_USAGE) if field in usage
    }
    if any(type(count) is not int or not 0 <= count < 2**53 for count in counts.values()):
        raise _invalid_stream()
    sources = event.get("sources", [])
    missing = event.get("missingCitations", [])
    if (
        not isinstance(sources, list)
        or not isinstance(missing, list)
        or any(not isinstance(citation_id, str) for citation_id in missing)
    ):
        raise _invalid_stream()
    normalized_sources = []
    for source in sources:
        if (
            not isinstance(source, dict)
            or type(source.get("n")) is not int
            or not 0 < source["n"] < 2**53
            or not all(isinstance(source.get(field), str) for field in _SOURCE_TEXT)
            or any(
                field in source and not isinstance(source[field], str)
                for field in _OPTIONAL_SOURCE_TEXT
            )
        ):
            raise _invalid_stream()
        normalized_sources.append(
            {
                field: source[field]
                for field in ("n", *_SOURCE_TEXT, *_OPTIONAL_SOURCE_TEXT)
                if field in source
            }
        )
    return {
        "report": answer,
        "usage": counts,
        "sources": normalized_sources,
        "missing_citations": missing,
        "duration_ms": duration,
    }


def _read_report(stdout: bytes, *, model_id: str) -> dict:
    session = turn = completed = None
    seq = -1
    started = False
    for raw in stdout.splitlines():
        try:
            envelope = json.loads(raw.decode("utf-8"))
        except (ValueError, RecursionError):
            raise _invalid_stream() from None
        if not isinstance(envelope, dict):
            raise _invalid_stream()
        version, number, event = (envelope.get(field) for field in ("v", "seq", "event"))
        if (
            type(version) is not int
            or version != _EVENT_VERSION
            or type(number) is not int
            or number <= seq
            or not isinstance(event, dict)
            or not isinstance(event.get("type"), str)
        ):
            raise _invalid_stream()
        seq = number
        kind = event["type"]
        if session is None:
            if (
                kind != "session.started"
                or event.get("version") != VERSION
                or event.get("model") != model_id
            ):
                raise _invalid_stream()
            session, turn = envelope.get("session"), envelope.get("turn")
            if not isinstance(session, str) or not session or not isinstance(turn, str) or not turn:
                raise _invalid_stream()
        elif (
            envelope.get("session") != session
            or envelope.get("turn") != turn
            or kind in {"session.started", "session.resumed"}
        ):
            raise _invalid_stream()
        if kind == "turn.started":
            if started or event.get("mode") != "auto" or "parent" in envelope or "run" in envelope:
                raise _invalid_stream()
            started = True
        elif kind == "turn.completed":
            if not started or completed is not None or "parent" in envelope or "run" in envelope:
                raise _invalid_stream()
            completed = _report_fields(event)
        elif kind in {"turn.failed", "turn.cancelled"}:
            raise _invalid_stream()
    if completed is None:
        raise _invalid_stream()
    return completed | {"session_id": session, "turn_id": turn}


def run_report(binary: Path, *, model: str, prompt: str) -> dict:
    """Run one explicitly configured question and return the upstream research report."""
    asset = _platform_asset()
    model_env = _model_environment(model)
    try:
        prompt_bytes = prompt.encode("utf-8")
    except UnicodeEncodeError:
        raise TradingAgentsCLIError("TradingAgents CLI prompt must be valid UTF-8") from None
    if not prompt.strip() or b"\0" in prompt_bytes or len(prompt_bytes) > _PROMPT_BYTES:
        raise TradingAgentsCLIError(
            "TradingAgents CLI prompt must contain 1 to 16384 UTF-8 bytes and no NUL"
        )
    binary_digest = BINARY_SHA256[asset]
    try:
        with TemporaryDirectory(prefix="tradingbot-ta-cli-") as temporary:
            root = Path(temporary).resolve()
            staged = root / "tradingagents"
            _stage_binary(binary, staged, binary_digest)
            home, work, temp = (root / name for name in ("home", "work", "tmp"))
            for directory in (home, work, temp):
                directory.mkdir(mode=0o700)
            env = model_env | {
                "HOME": str(home),
                "TMPDIR": str(temp),
                "TRADINGAGENTS_HOME": str(root / "state"),
                "TRADINGAGENTS_NO_UPDATE_CHECK": "1",
                "TRADINGAGENTS_SYNC": "off",
            }
            args = [str(staged), "--json", f"--model={model}", f"--prompt={prompt}"]
            args.extend(f"--limit={limit}" for limit in _LIMITS)
            stdout = _run_jsonl(args, cwd=work, env=env)
    except OSError:
        raise TradingAgentsCLIError(
            "Could not stage or run the pinned TradingAgents CLI binary"
        ) from None
    report = _read_report(stdout, model_id=model.partition("/")[2])
    try:
        serialized = json.dumps(report, ensure_ascii=False)
        serialized.encode("utf-8")
    except UnicodeEncodeError:
        raise _invalid_stream() from None
    if any(
        json.dumps(value, ensure_ascii=False)[1:-1] in serialized
        for name, value in model_env.items()
        if name.endswith("_API_KEY")
    ):
        raise TradingAgentsCLIError("TradingAgents CLI report contained a model credential")
    return {
        "report_schema_version": "0.1",
        "report": report["report"],
        "usage": report["usage"],
        "sources": report["sources"],
        "missing_citations": report["missing_citations"],
        "provenance": {
            "upstream_version": VERSION,
            "upstream_sha": SOURCE_COMMIT,
            "binary_asset": asset,
            "binary_sha256": binary_digest,
            "model": model,
            "event_schema_version": _EVENT_VERSION,
            "session_id": report["session_id"],
            "turn_id": report["turn_id"],
            "duration_ms": report["duration_ms"],
        },
    }
