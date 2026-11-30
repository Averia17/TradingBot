"""Private stdio adapter for the pinned programmatic TradingAgents worker runtime."""

import json
import math
import os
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


class WorkerEngineError(RuntimeError):
    """The TradingAgents worker subprocess could not finish its protocol."""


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
            raise WorkerEngineError("TradingAgents worker subprocess timed out")
        return min(remaining, _CHECK_INTERVAL)

    next_id = 1
    result = None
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
            if result is not None or not isinstance(event, dict):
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
            else:
                raise WorkerEngineError("Invalid TradingAgents worker protocol event")

        while True:
            try:
                code = process.wait(timeout=time_left())
                break
            except subprocess.TimeoutExpired:
                continue
        if code != 0 or result is None:
            raise WorkerEngineError("TradingAgents worker subprocess did not complete successfully")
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
            raise WorkerEngineError("TradingAgents worker subprocess timed out")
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
