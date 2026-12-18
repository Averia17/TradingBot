"""Private stdio adapter for the pinned programmatic TradingAgents worker runtime."""

import json
import math
import os
import re
import subprocess
from collections.abc import Callable
from functools import cache
from pathlib import Path
from queue import Empty, Full, Queue, SimpleQueue
from tempfile import TemporaryDirectory
from threading import Event, Thread
from time import monotonic

_BRIDGE_DIR = Path(__file__).resolve().parent
_FRAME_BYTES = 8 * 1024**2
_CHECK_INTERVAL = 0.1
_PROVIDER_ERROR_FIELDS = {
    "code": re.compile(r"[a-z][a-z0-9_]{0,47}"),
    "type": re.compile(r"[a-z][a-z0-9_]{0,47}"),
    "parameter": re.compile(r"[a-z][a-z0-9_.]{0,47}"),
    "request_id": re.compile(r"(?:req_[0-9a-f]{24,64}|[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})", re.I),
}


class WorkerEngineError(RuntimeError):
    """The TradingAgents worker subprocess could not finish its protocol."""


class WorkerDiagnostic(WorkerEngineError):
    """Only allowlisted diagnostics can reach operator logs."""

    messages = {
        "bridge_failed": "TradingAgents subprocess exited without a result or diagnostic",
        "bridge_timeout": "TradingAgents worker subprocess timed out",
        "chatgpt_sign_in_required": "TradingAgents needs a valid ChatGPT sign-in",
        "chatgpt_auth_unavailable": "Could not reach or verify the ChatGPT sign-in service",
        "chatgpt_refresh_rejected": "ChatGPT rejected the saved session renewal; sign in again",
        "openai_credentials_invalid": "Check the configured OpenAI API key source",
        "provider_auth_rejected": "Model API rejected the provider credentials",
        "provider_context_limit": "The input exceeds the model context limit",
        "provider_rate_limit": "The provider reported a usage or rate limit",
        "provider_model_unavailable": "The configured model was not found or is inaccessible",
        "provider_http_error": "Model API returned an unsuccessful HTTP response",
        "provider_network_error": "Connection to the model API failed during dispatch",
        "provider_timeout": "The provider attempt reached its deadline",
        "provider_output_limit": "The model stopped at its output limit",
        "provider_output_filtered": "The model response was filtered",
        "provider_incomplete_stream": "The model stream ended without a complete response",
        "provider_response_too_large": "The model response exceeded the worker byte limit",
        "provider_invalid_json": "The completed model output was not valid JSON",
        "provider_invalid_schema": "The model output failed the intent schema or amount encoding",
        "decision_validation_failed": "The proposal failed portfolio, horizon or evidence validation",
        "research_call_budget_denied": "Trading API denied the model call under its research budget",
    }

    def __init__(
        self, code: str, model_dispatched: bool | None = None, http_status: int | None = None,
        *, provider_error: dict[str, str] | None = None,
    ):
        self.code = code
        self.model_dispatched = model_dispatched
        self.http_status = http_status
        self.provider_error = provider_error or {}
        status = f" (HTTP {http_status})" if http_status is not None else ""
        super().__init__(f"{code}: {self.messages[code]}{status}")

    @classmethod
    def from_frame(cls, frame: dict) -> "WorkerDiagnostic":
        code = frame.get("code")
        dispatched = frame.get("model_dispatched")
        status = frame.get("http_status")
        fields = {"type", "code", "model_dispatched", "http_status"}
        provider_error = frame.get("provider_error", {})
        if (
            frame.keys() not in (fields, fields | {"provider_error"})
            or not isinstance(code, str) or code not in cls.messages
            or type(dispatched) is not bool
            or status is not None and (type(status) is not int or not 400 <= status <= 599)
            or not isinstance(provider_error, dict)
            or provider_error and (not dispatched or status is None)
            or any(
                field not in _PROVIDER_ERROR_FIELDS or not isinstance(value, str)
                or not _PROVIDER_ERROR_FIELDS[field].fullmatch(value)
                for field, value in provider_error.items()
            )
        ):
            raise WorkerEngineError("Invalid TradingAgents worker diagnostic frame")
        return cls(code, dispatched, status, provider_error=provider_error)


@cache
def configured_runtime():
    """Return the runtime verified for this worker process and its result provenance."""
    from tradingbot.tradingagents_worker_runtime import verify_worker_runtime

    return verify_worker_runtime()


def _wire_frame(value: dict) -> bytes:
    try:
        encoded = json.dumps(value, ensure_ascii=False, allow_nan=False).encode("utf-8") + b"\n"
    except (ValueError, TypeError, RecursionError):
        raise WorkerEngineError("Invalid TradingAgents worker protocol frame") from None
    if len(encoded) > _FRAME_BYTES:
        raise WorkerEngineError("TradingAgents worker protocol frame exceeded its size limit")
    return encoded


def _receive(pipe, events: Queue, stopped: Event) -> None:
    while not stopped.is_set():
        try:
            wire = pipe.readline(_FRAME_BYTES + 1)
        except OSError:
            wire = b""
        while not stopped.is_set():
            try:
                events.put(wire, timeout=_CHECK_INTERVAL)
                break
            except Full:
                continue
        if not wire or len(wire) > _FRAME_BYTES:
            return


def _send(pipe, messages: SimpleQueue) -> None:
    try:
        with pipe:
            while (frame := messages.get()) is not None:
                pipe.write(frame)
                pipe.flush()
    except OSError:
        pass  # The subprocess closed the pipe or was cancelled by the parent.


def _exchange(process, first, handle_call, ensure_active, deadline) -> dict:
    events: Queue[bytes] = Queue(maxsize=1)
    messages: SimpleQueue[bytes | None] = SimpleQueue()
    stopped = Event()
    assert process.stdin is not None and process.stdout is not None
    sender = Thread(target=_send, args=(process.stdin, messages), daemon=True)
    receiver = Thread(target=_receive, args=(process.stdout, events, stopped), daemon=True)
    def time_left() -> float:
        ensure_active()
        remaining = deadline - monotonic()
        if remaining <= 0:
            raise WorkerDiagnostic("bridge_timeout")
        return min(remaining, _CHECK_INTERVAL)

    next_id = 1
    result = None
    failure = None
    try:
        messages.put(first)
        sender.start()
        receiver.start()
        while True:
            try:
                wire = events.get(timeout=time_left())
            except Empty:
                continue
            if not wire:
                break
            if len(wire) > _FRAME_BYTES or not wire.endswith(b"\n"):
                raise WorkerEngineError("Invalid TradingAgents worker protocol frame size")
            try:
                event = json.loads(wire.decode("utf-8"))
            except (ValueError, RecursionError):
                raise WorkerEngineError("Invalid TradingAgents worker protocol frame") from None
            if result is not None or failure is not None or not isinstance(event, dict):
                raise WorkerEngineError("Invalid TradingAgents worker protocol event order")
            kind = event.get("type")
            if (
                kind == "call"
                and type(event.get("id")) is int
                and event["id"] == next_id
                and isinstance(event.get("request"), dict)
            ):
                time_left()
                response = handle_call(event["request"])
                time_left()
                if not isinstance(response, dict):
                    raise WorkerEngineError("Invalid TradingAgents worker protocol reply")
                messages.put(_wire_frame({"type": "reply", "id": next_id, "response": response}))
                next_id += 1
            elif kind == "complete" and isinstance(event.get("result"), dict):
                result = event["result"]
                messages.put(None)
            elif kind == "failure":
                failure = WorkerDiagnostic.from_frame(event)
                messages.put(None)
            else:
                raise WorkerEngineError("Invalid TradingAgents worker protocol event")

        while True:
            try:
                code = process.wait(timeout=time_left())
                break
            except subprocess.TimeoutExpired:
                continue
        if code == 1 and failure is not None:
            raise failure
        if code != 0 or result is None:
            raise WorkerDiagnostic("bridge_failed")
        ensure_active()
        return result
    finally:
        stopped.set()
        messages.put(None)
        if process.poll() is None:
            process.kill()
        process.wait()
        for thread in (sender, receiver):
            if thread.ident is not None:
                thread.join()


def run_engine_bridge(
    entrypoint: str,
    request: dict,
    handle_call: Callable[[dict], dict],
    *,
    ensure_active: Callable[[], None],
    timeout: float,
    env: dict[str, str] | None = None,
) -> dict:
    """Exchange bounded JSONL with one approved package entry point for an attempt."""
    ensure_active()
    if not math.isfinite(timeout) or timeout <= 0:
        raise WorkerEngineError("Invalid TradingAgents worker subprocess timeout")
    if Path(entrypoint).name != entrypoint or not entrypoint.endswith(".mjs"):
        raise WorkerEngineError("Invalid TradingAgents worker entry point")
    deadline = monotonic() + timeout
    first = _wire_frame({"type": "start", "request": request})
    runtime = configured_runtime()
    with TemporaryDirectory(prefix="tradingbot-ta-worker-") as temporary:
        child_env = {
            name: os.environ[name] for name in ("SystemRoot", "WINDIR") if name in os.environ
        }
        child_env.update(env or {})
        child_env.update(
            {name: temporary for name in ("HOME", "USERPROFILE", "TMPDIR", "TMP", "TEMP")}
        )
        args = [
            str(runtime.node),
            str(_BRIDGE_DIR / entrypoint),
            str(runtime.source),
            runtime.version,
        ]
        ensure_active()
        if deadline <= monotonic():
            raise WorkerDiagnostic("bridge_timeout")
        try:
            process = subprocess.Popen(
                args,
                cwd=temporary,
                env=child_env,
                stdin=subprocess.PIPE,
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,
            )
        except OSError:
            raise WorkerEngineError(
                "Could not start the pinned TradingAgents worker runtime"
            ) from None
        with process:
            return _exchange(process, first, handle_call, ensure_active, deadline)


def run_archived_engine(
    context: dict,
    model: Callable[[dict], dict],
    *,
    ensure_active: Callable[[], None],
    timeout: float,
) -> dict[str, str]:
    """Collect reports using the real engine and only the caller's archive and model."""
    reports = run_engine_bridge(
        "engine.mjs", context, model, ensure_active=ensure_active, timeout=timeout
    )
    expected = {question["key"] for question in context["questions"]}
    if set(reports) != expected or any(
        not isinstance(value, str) or not value.strip() for value in reports.values()
    ):
        raise WorkerEngineError("TradingAgents worker returned an invalid archive report")
    return reports
