"""Run one leased research attempt at a time through Trading API."""

import json
import logging
import re
from collections.abc import Callable
from concurrent.futures import Future, ThreadPoolExecutor, wait
from dataclasses import dataclass, replace
from datetime import UTC, datetime
from functools import partial
from http.client import HTTPConnection, HTTPException, HTTPSConnection
from pathlib import Path
from threading import Event, Lock, Timer
from time import monotonic
from typing import TYPE_CHECKING
from urllib.parse import urlsplit
from uuid import UUID, uuid4

from tradingbot.adapters.tradingagents_worker import WorkerDiagnostic
from tradingbot.failures import ResearchFailure, ResearchFailureCode
from tradingbot.llm_usage import LLMCall
from tradingbot.operations import AlertReporter, https_read_status, worker_readiness
from tradingbot.prepared_analysis import MAX_PREPARED_COMPLETION_BYTES
from tradingbot.snapshots import ArchiveReference

if TYPE_CHECKING:
    from tradingbot.adapters.prepared_provider import ProviderConfig

_LOG = logging.getLogger(__name__)
_JOBS_PATH = "/v1/research/jobs/"
_MAX_PROVIDER_CONFIG_BYTES = 4096
_MAX_REQUEST_BYTES = 256 * 1024
_MAX_RESPONSE_BYTES = 512 * 1024
_MAX_COMPLETION_RESPONSE_BYTES = MAX_PREPARED_COMPLETION_BYTES + 4096
_CONTROL_ALERT_DELAY_SECONDS = 30
_PROVIDER_STARTUP_GRACE_SECONDS = 90
_PROVIDER_STARTUP_POLL_SECONDS = 5
_RESULT_KEYS = {"result_schema_version", "batch", "reports", "metadata"}
_PERMIT_KEYS = {"job_id", "call_id", "attempt"}
_USAGE_KEYS = {"job_id", "call_id", "attempt", "recorded_at"}
_LEASE_KEYS = {
    "job_id",
    "status",
    "worker_id",
    "claim_id",
    "lease_token",
    "attempt",
    "lease_expires_at",
    "attempt_deadline",
}
Analyzer = Callable[[dict, int, datetime, Event], dict]


class ControlError(RuntimeError):
    def __init__(
        self, *, status: int | None = None, retryable: bool = False, operation: str = "",
        reason: str = "",
    ):
        self.status = status
        self.retryable = retryable
        self.operation = operation
        message = f"Trading API returned HTTP {status}" if status else "Trading API response unavailable"
        super().__init__(f"{message} ({reason})" if reason else message)

    def attempt_code(self) -> str:
        if self.operation in {"authorize-call", "record-call", "complete", "heartbeat"}:
            outcome = "unconfirmed" if self.retryable or self.status is None else "refused"
            return f"research_{self.operation.replace('-', '_')}_{outcome}"
        return "research_control_unavailable"


class CallBudgetDenied(ControlError):
    def __init__(self):
        super().__init__(status=422)


def _encode(value: dict) -> bytes:
    return json.dumps(value, sort_keys=True, separators=(",", ":"), allow_nan=False).encode()


def _object(pairs: list[tuple[str, object]]) -> dict:
    value = dict(pairs)
    if len(value) != len(pairs):
        raise ValueError("duplicate JSON field")
    return value


def load_provider_config(path: Path) -> dict:
    with path.open("rb") as source:
        raw = source.read(_MAX_PROVIDER_CONFIG_BYTES + 1)
    if len(raw) > _MAX_PROVIDER_CONFIG_BYTES:
        raise ValueError("provider configuration exceeds file limit")
    try:
        config = json.loads(raw, object_pairs_hook=_object)
    except (ValueError, RecursionError):
        raise ValueError("invalid provider configuration") from None
    if not isinstance(config, dict):
        raise ValueError("provider configuration must be an object")
    return config


def _timestamp(value: str) -> datetime:
    parsed = datetime.fromisoformat(value)
    if parsed.utcoffset() is None:
        raise ValueError("timestamp must be offset-aware")
    return parsed.astimezone(UTC)


def _remaining(deadline: datetime) -> float:
    return (deadline - datetime.now(UTC)).total_seconds()


class ControlClient:
    def __init__(self, origin: str, timeout: float, *, worker_token: str | None = None):
        if worker_token and not re.fullmatch(r"[0-9a-f]{64}", worker_token):
            raise ValueError("research worker token must contain 64 lowercase hexadecimal characters")
        try:
            parsed = urlsplit(origin)
            port = parsed.port
            if (
                parsed.scheme not in {"http", "https"}
                or not parsed.hostname
                or parsed.path not in {"", "/"}
                or parsed.username is not None
                or parsed.password is not None
                or "?" in origin
                or "#" in origin
            ):
                raise ValueError
        except ValueError:
            raise ValueError(
                "Trading API URL must be an HTTP or HTTPS origin without credentials"
            ) from None
        self._connection = HTTPSConnection if parsed.scheme == "https" else HTTPConnection
        self._host = parsed.hostname
        self._port = port
        self._timeout = timeout
        self._worker_token = worker_token
        self.last_progress: float | None = None
        self.unavailable_since: float | None = None
        self.last_alert: float | None = None
        self.report_attempts = False

    def post(
        self, endpoint: str, body: bytes, expected: tuple[int, ...], timeout: float | None = None
    ) -> dict | None:
        limit = (
            MAX_PREPARED_COMPLETION_BYTES if endpoint.endswith("/complete") else _MAX_REQUEST_BYTES
        )
        if len(body) > limit:
            raise ValueError("Trading API request exceeds body limit")
        try:
            return self._request("POST", _JOBS_PATH + endpoint, body, expected, timeout)
        except ControlError as exc:
            exc.operation = endpoint.rsplit("/", 1)[-1]
            raise

    def get(self, path: str) -> dict | None:
        return self._request("GET", path, None, (200,), None)

    def _request(
        self,
        method: str,
        path: str,
        body: bytes | None,
        expected: tuple[int, ...],
        timeout: float | None,
    ) -> dict | None:
        budget = self._timeout if timeout is None else min(self._timeout, timeout)
        if budget <= 0:
            raise ControlError()
        response_limit = (
            _MAX_COMPLETION_RESPONSE_BYTES
            if method == "POST" and path.endswith("/complete") else _MAX_RESPONSE_BYTES
        )
        # The direct HTTP connection does not consult proxies or follow redirects.
        connection = self._connection(self._host, self._port, timeout=budget)
        try:
            headers = {"Content-Type": "application/json"} if body is not None else {}
            if self._worker_token and path.startswith(_JOBS_PATH):
                headers["Authorization"] = "Bearer " + self._worker_token
            connection.request(method, path, body, headers)
            with connection.getresponse() as response:
                status = response.status
                if status not in expected:
                    if status == 422 and path.endswith("/authorize-call"):
                        payload = response.read(129)
                        try:
                            denial = json.loads(payload, object_pairs_hook=_object)
                        except (ValueError, RecursionError):
                            denial = None
                        if denial == {"error": "budget_exhausted"}:
                            raise CallBudgetDenied()
                    raise ControlError(
                        status=status,
                        retryable=status in (408, 429) or status >= 500 or 200 <= status < 300,
                    )
                if status == 204:
                    return None
                payload = response.read(response_limit + 1)
            if len(payload) > response_limit:
                raise ControlError(retryable=True)
            decoded = json.loads(payload, object_pairs_hook=_object)
            if not isinstance(decoded, dict):
                raise ControlError(retryable=True)
            return decoded
        except (OSError, HTTPException, ValueError, RecursionError) as exc:
            raise ControlError(retryable=True, reason=type(exc).__name__) from None
        finally:
            connection.close()


@dataclass(frozen=True)
class _Lease:
    job_id: str
    claim_id: str
    token: str
    attempt: int
    expires: datetime
    deadline: datetime

    @classmethod
    def from_response(cls, response: dict, worker_id: str, claim_id: str) -> "_Lease":
        try:
            job_id, token = response["job_id"], response["lease_token"]
            attempt = response["attempt"]
            expires, deadline = map(
                _timestamp, (response["lease_expires_at"], response["attempt_deadline"])
            )
            if (
                response["status"] != "leased"
                or response["worker_id"] != worker_id
                or response["claim_id"] != claim_id
                or str(UUID(job_id)) != job_id
                or str(UUID(token)) != token
                or type(attempt) is not int
                or not 1 <= attempt <= 5
                or expires > deadline
            ):
                raise ValueError
        except (AttributeError, ValueError, KeyError, TypeError, OverflowError):
            raise ControlError(retryable=True) from None
        return cls(job_id, claim_id, token, attempt, expires, deadline)


class _LeaseWatchdog:
    """Cancel the analyzer at the last confirmed expiry even during an HTTP request."""

    def __init__(self, expires: datetime):
        self.cancelled = Event()
        self._lock = Lock()
        self._expires = expires
        self._timer = self._start_timer(expires)

    def _start_timer(self, expires: datetime) -> Timer:
        timer = Timer(max(0, _remaining(expires)), self._expire, args=(expires,))
        timer.daemon = True
        timer.start()
        return timer

    def _expire(self, expires: datetime) -> None:
        with self._lock:
            if self._expires == expires:
                self.cancelled.set()

    def extend(self, expires: datetime) -> bool:
        with self._lock:
            if self.cancelled.is_set() or _remaining(self._expires) <= 0:
                self.cancelled.set()
                return False
            if expires > self._expires:
                self._timer.cancel()
                self._expires = expires
                self._timer = self._start_timer(expires)
            return True

    def remaining(self) -> float:
        with self._lock:
            remaining = _remaining(self._expires)
            if remaining <= 0:
                self.cancelled.set()
            return 0 if self.cancelled.is_set() else remaining

    def close(self) -> None:
        self._timer.cancel()


@dataclass(frozen=True)
class _Worker:
    control: ControlClient
    worker_id: str
    stop: Event
    poll_interval: float
    heartbeat_interval: float
    archive_root: Path
    identity_registry: ArchiveReference
    provider_config: "ProviderConfig"
    alerts: AlertReporter

    def run(self, check_provider: Callable[[], dict[str, str]]) -> None:
        if not self.wait_for_call_usage() or not self.wait_for_provider(check_provider):
            return
        _LOG.info(
            "Research worker ready provider=%s model=%s",
            self.provider_config.llm_provider,
            self.provider_config.deep_think_llm,
        )
        claim_id = str(uuid4())
        while not self.stop.is_set():
            try:
                claimed = self.claim(claim_id)
            except ControlError as exc:
                if exc.status == 409:
                    self.report_control_recovery()
                    claim_id = str(uuid4())
                elif not exc.retryable:
                    self.alerts.send("claim_refused", _control_incident())
                    raise
                else:
                    _LOG.warning("Research claim response unavailable claim_id=%s: %s", claim_id, exc)
                    self.report_control_failure("claim_unavailable")
                # The acknowledgement may have been lost. Replay its claim ID.
                self.stop.wait(self.poll_interval)
                continue
            self.report_control_recovery()
            if claimed is None:
                self.stop.wait(self.poll_interval)
            else:
                if not self.run_attempt(*claimed):
                    return
            claim_id = str(uuid4())

    def wait_for_provider(self, check: Callable[[], dict[str, str]]) -> bool:
        alert_at = monotonic() + _PROVIDER_STARTUP_GRACE_SECONDS
        while not self.stop.is_set():
            failures = {name: status for name, status in check().items() if status != "ok"}
            if self.stop.is_set():
                return False
            if not failures:
                return True
            now = monotonic()
            if now >= alert_at:
                _LOG.warning("Research provider startup checks failed: %s", failures)
                self.alerts.send(_provider_startup_alert(failures), _control_incident())
                alert_at = now + 300
            self.stop.wait(_PROVIDER_STARTUP_POLL_SECONDS)
        return False

    def claim(self, claim_id: str) -> tuple[_Lease, dict] | None:
        identity = {
            "worker_id": self.worker_id,
            "claim_id": claim_id,
            "identity_registry_sha256": self.identity_registry.sha256,
            "analysis_mode": "prepared_provider",
        }
        if self.control.report_attempts:
            identity["attempt_reporting"] = "v1"
        claim = self.control.post("claim", _encode(identity), (200, 204))
        if claim is None:
            self.control.last_progress = monotonic()
            return None
        lease = _Lease.from_response(claim, self.worker_id, claim_id)
        request = claim.get("request")
        if (
            claim.keys() != (_LEASE_KEYS | {"request"})
            or not isinstance(request, dict)
            or request.get("job_id") != lease.job_id
            or request.get("job_schema_version") != "0.3"
            or request.get("analysis_mode") != "prepared_provider"
            or request.get("identity_registry") != self.identity_registry.model_dump(mode="json")
        ):
            raise ControlError(retryable=True)
        self.control.last_progress = monotonic()
        return lease, request

    def run_attempt(self, lease: _Lease, request: dict) -> bool:
        try:
            self.process(lease, request)
        except Exception as exc:
            diagnostic = None
            control_error = None
            failure = None
            cause = exc
            for _ in range(6):
                if isinstance(cause, WorkerDiagnostic):
                    diagnostic = cause
                    break
                if isinstance(cause, ResearchFailure):
                    failure = cause
                    break
                if isinstance(cause, ControlError):
                    control_error = cause
                    break
                cause = cause.__cause__
                if cause is None:
                    break
            code, status, provider_error = "research_internal_error", None, {}
            if diagnostic:
                code, status = diagnostic.code, diagnostic.http_status
                provider_error = diagnostic.provider_error
                if code in {"provider_http_error", "provider_context_limit"} and status == 400:
                    reason = provider_error.get("code")
                    if code == "provider_context_limit" and reason is None:
                        reason = "context_length_exceeded"
                    code = "provider_bad_request"
                    if reason in {
                        "content_policy_violation", "context_length_exceeded", "invalid_json_schema",
                        "invalid_type", "invalid_value", "missing_required_parameter", "model_not_found",
                        "unknown_parameter", "unsupported_parameter", "unsupported_value",
                    }:
                        code += "_" + reason
            elif failure:
                code = failure.code
            elif control_error:
                code, status = control_error.attempt_code(), control_error.status
            _LOG.warning(
                "Research attempt incomplete job=%s attempt=%d provider=%s model=%s "
                "error=%s model_dispatched=%s http_status=%s code=%s "
                "provider_error_code=%s provider_error_type=%s provider_parameter=%s provider_request_id=%s",
                lease.job_id,
                lease.attempt,
                self.provider_config.llm_provider,
                self.provider_config.deep_think_llm,
                type(exc).__name__,
                diagnostic.model_dispatched if diagnostic is not None else None,
                status,
                code,
                provider_error.get("code"),
                provider_error.get("type"),
                provider_error.get("parameter"),
                provider_error.get("request_id"),
            )
            # Trading API already reports the cause of a budget denial to operations.
            if code != "research_call_budget_denied":
                self.report_attempt_failure(lease, code)
            if isinstance(exc, ControlError) and exc.status == 404:
                return self.wait_for_call_usage()
        return True

    def report_attempt_failure(self, lease: _Lease, code: str) -> None:
        reference = f"{lease.job_id}:{lease.attempt}"
        if self.control.report_attempts:
            body = _encode({"worker_id": self.worker_id, "lease_token": lease.token, "code": code})
            for _ in range(2):
                try:
                    self.control.post(lease.job_id + "/fail-attempt", body, (204,))
                    return
                except ControlError as exc:
                    if exc.status == 409:
                        # The queue owns expiry reporting after the lease ends.
                        return
                    if not exc.retryable:
                        break
        elif code in {"chatgpt_auth_unavailable", "provider_network_error"}:
            # Keep the existing incident grouping with older Trading API versions.
            reference = lease.job_id
        self.alerts.send(code, reference)

    def wait_for_call_usage(self) -> bool:
        while not self.stop.is_set():
            try:
                capabilities = self.control.get("/v1/capabilities")
            except ControlError as exc:
                if not exc.retryable:
                    raise
                _LOG.warning("Research capabilities response unavailable: %s", exc)
                self.report_control_failure("control_api_unavailable")
                self.stop.wait(self.poll_interval)
                continue
            if capabilities is not None and capabilities.get("research_call_usage") is True:
                jobs = capabilities.get("research_job_schema_versions")
                results = capabilities.get("research_result_schema_versions")
                if not (
                    isinstance(jobs, list) and "0.3" in jobs
                    and isinstance(results, list) and "0.4" in results
                ):
                    raise RuntimeError("Trading API does not advertise prepared-provider research")
                self.control.report_attempts = capabilities.get("research_attempt_reporting") is True
                self.report_control_recovery()
                return True
            message = "Trading API does not advertise durable research call usage"
            _LOG.error(message)
            raise RuntimeError(message)
        return False

    def renew(self, lease: _Lease) -> _Lease | None:
        identity = _encode({"worker_id": self.worker_id, "lease_token": lease.token})
        while not self.stop.is_set() and (remaining := _remaining(lease.expires)) > 0:
            try:
                response = self.control.post(
                    lease.job_id + "/heartbeat", identity, (200,), remaining
                )
                if response is None or response.keys() != _LEASE_KEYS:
                    raise ControlError(retryable=True)
                updated = _Lease.from_response(response, self.worker_id, lease.claim_id)
                if (
                    replace(updated, expires=lease.expires) != lease
                    or updated.expires < lease.expires
                ):
                    raise ControlError(retryable=True)
                self.control.last_progress = monotonic()
                return updated if _remaining(lease.expires) > 0 else None
            except ControlError as exc:
                if exc.status in (404, 409):
                    return None
                if not exc.retryable:
                    raise
                self.stop.wait(max(0, min(self.poll_interval, _remaining(lease.expires))))
        return None

    def process(self, lease: _Lease, request: dict) -> None:
        active = self.renew(lease)
        if self.stop.is_set():
            return
        if active is None:
            raise ResearchFailure(ResearchFailureCode.ATTEMPT_ENDED)
        watchdog = _LeaseWatchdog(active.expires)
        try:
            analyze = self.attempt_analyzer(active, watchdog)
            with ThreadPoolExecutor(max_workers=1, thread_name_prefix="research") as executor:
                pending = executor.submit(
                    analyze, request, active.attempt, active.deadline, watchdog.cancelled
                )
                try:
                    completed = self.await_result(pending, active, watchdog)
                finally:
                    if not pending.done():
                        watchdog.cancelled.set()
        finally:
            watchdog.close()
        if completed is None:
            if not self.stop.is_set():
                # The analyzer may have stopped on a specific control failure
                # while the heartbeat loop was leaving the expired lease.
                pending.result()
                raise ResearchFailure(ResearchFailureCode.ATTEMPT_ENDED)
            return
        active, result = completed
        if self.stop.is_set():
            return
        if watchdog.cancelled.is_set() or _remaining(active.expires) <= 0:
            raise ResearchFailure(ResearchFailureCode.ATTEMPT_ENDED)
        self.publish(active, result)

    def attempt_analyzer(self, lease: _Lease, watchdog: _LeaseWatchdog) -> Analyzer:
        from tradingbot.adapters.prepared_provider import analyze_prepared_provider

        return partial(
            analyze_prepared_provider,
            provider_config=self.provider_config,
            archive_root=self.archive_root,
            owner_identity_registry=self.identity_registry,
            authorize_call=partial(self.authorize_call, lease, watchdog),
            record_call=partial(self.record_call, lease, watchdog),
        )

    def await_result(
        self, pending: Future[dict], lease: _Lease, watchdog: _LeaseWatchdog
    ) -> tuple[_Lease, dict] | None:
        next_heartbeat = self.heartbeat_at(lease)
        while not self.stop.is_set() and not watchdog.cancelled.is_set():
            if pending.done():
                return lease, pending.result()
            if monotonic() >= next_heartbeat:
                updated = self.renew(lease)
                if updated is None or not watchdog.extend(updated.expires):
                    return None
                lease = updated
                next_heartbeat = self.heartbeat_at(lease)
            wait(
                (pending,),
                timeout=max(0, min(0.1, next_heartbeat - monotonic(), _remaining(lease.expires))),
            )
        return None

    def heartbeat_at(self, lease: _Lease) -> float:
        remaining = _remaining(lease.expires)
        return monotonic() + (
            remaining
            if lease.expires == lease.deadline
            else min(self.heartbeat_interval, remaining / 2)
        )

    def authorize_call(self, lease: _Lease, watchdog: _LeaseWatchdog, run_id: UUID) -> None:
        try:
            self._post_call(
                lease, watchdog, "/authorize-call", run_id, {"call_id": str(run_id)}, _valid_permit
            )
        except CallBudgetDenied as exc:
            raise WorkerDiagnostic("research_call_budget_denied", False, exc.status) from exc

    def report_control_failure(self, code: str) -> None:
        now = monotonic()
        since = self.control.unavailable_since
        if since is None:
            self.control.unavailable_since = now
            return
        if now - since < _CONTROL_ALERT_DELAY_SECONDS:
            return
        # A sustained outage needs one signal per five minutes.
        last = self.control.last_alert
        if last is None or now - last >= 300:
            self.control.last_alert = now
            self.alerts.send(code, _control_incident())

    def report_control_recovery(self) -> None:
        since = self.control.unavailable_since
        if since is not None:
            self.control.unavailable_since = None
            _LOG.info("Research control API recovered after %.1f seconds", monotonic() - since)

    def record_call(self, lease: _Lease, watchdog: _LeaseWatchdog, call: LLMCall) -> None:
        self._post_call(
            lease,
            watchdog,
            "/record-call",
            call.run_id,
            {
                "call_usage_schema_version": "0.2",
                "call": call.model_dump(mode="json"),
            },
            _valid_usage_receipt,
        )

    def _post_call(
        self,
        lease: _Lease,
        watchdog: _LeaseWatchdog,
        suffix: str,
        run_id: UUID,
        fields: dict,
        validate: Callable[[dict], bool],
    ) -> None:
        body = _encode(fields | {"worker_id": self.worker_id, "lease_token": lease.token})
        operation = suffix[1:]
        for transmission in range(3):
            if self.stop.is_set() or (remaining := watchdog.remaining()) <= 0:
                raise ResearchFailure(ResearchFailureCode.ATTEMPT_ENDED)
            try:
                response = self.control.post(lease.job_id + suffix, body, (200, 201), remaining)
                if (
                    response is None
                    or response.get("job_id") != lease.job_id
                    or response.get("call_id") != str(run_id)
                    or type(response.get("attempt")) is not int
                    or response.get("attempt") != lease.attempt
                    or not validate(response)
                ):
                    raise ControlError(retryable=True, operation=operation)
            except ControlError as exc:
                terminal = not exc.retryable or transmission == 2
                if terminal:
                    _LOG.warning(
                        "Research call control failed job=%s attempt=%d call_id=%s operation=%s "
                        "http_status=%s",
                        lease.job_id, lease.attempt, run_id, suffix[1:], exc.status,
                    )
                if exc.status in (404, 409):
                    watchdog.cancelled.set()
                if terminal:
                    raise
                watchdog.cancelled.wait(min(self.poll_interval, watchdog.remaining()))
            else:
                if self.stop.is_set() or watchdog.remaining() <= 0:
                    raise ResearchFailure(ResearchFailureCode.ATTEMPT_ENDED)
                return

    def publish(self, lease: _Lease, result: dict) -> None:
        if (
            not isinstance(result, dict)
            or result.keys() != _RESULT_KEYS
            or result["result_schema_version"] != "0.4"
        ):
            raise ResearchFailure(ResearchFailureCode.RESULT_INVALID)
        expected = _encode(result)
        body = _encode(result | {"worker_id": self.worker_id, "lease_token": lease.token})
        remaining = _remaining(lease.expires)
        if remaining <= 0:
            raise ResearchFailure(ResearchFailureCode.ATTEMPT_ENDED)
        for transmission in range(3):
            if self.stop.is_set():
                return
            try:
                # Trading API can replay a committed response after the original lease expires.
                response = self.control.post(
                    lease.job_id + "/complete",
                    body,
                    (200, 201),
                    remaining if transmission == 0 else None,
                )
                if (
                    response is None
                    or response.keys() != {"job_id", "status", "attempt", "completed_at", "result"}
                    or response["job_id"] != lease.job_id
                    or response["status"] != "completed"
                    or type(response["attempt"]) is not int
                    or response["attempt"] != lease.attempt
                    or not _valid_receipt(response, expected)
                ):
                    raise ControlError(retryable=True, operation="complete")
            except ControlError as exc:
                if not exc.retryable or transmission == 2:
                    raise
                self.stop.wait(self.poll_interval)
            else:
                _LOG.info("Research result saved job=%s attempt=%d", lease.job_id, lease.attempt)
                return


def _valid_receipt(response: dict, expected: bytes) -> bool:
    try:
        _timestamp(response["completed_at"])
        return _encode(response["result"]) == expected
    except (TypeError, ValueError, OverflowError, RecursionError):
        return False


def _valid_permit(response: dict) -> bool:
    if response.keys() == _PERMIT_KEYS:
        return True
    remaining = response.get("remaining_llm_calls")
    return response.keys() == _PERMIT_KEYS | {"remaining_llm_calls"} and type(remaining) is int and 0 <= remaining < 64


def _valid_usage_receipt(response: dict) -> bool:
    if response.keys() != _USAGE_KEYS or not isinstance(response["recorded_at"], str):
        return False
    try:
        _timestamp(response["recorded_at"])
    except (ValueError, OverflowError):
        return False
    return True


def _control_incident() -> str:
    now = datetime.now(UTC)
    return now.replace(minute=now.minute // 5 * 5).strftime("%Y%m%dT%H%MZ")


def _provider_startup_alert(failures: dict[str, str]) -> str:
    if "chatgpt_auth_file" in failures:
        return "chatgpt_sign_in_required"
    if "chatgpt_auth_api" in failures:
        return "chatgpt_auth_unavailable"
    match failures.get("openai_model_api"):
        case "missing_credentials":
            return "openai_credentials_invalid"
        case "http_401" | "http_403":
            return "provider_auth_rejected"
        case "http_404":
            return "provider_model_unavailable"
        case "http_429":
            return "provider_rate_limit"
    return "provider_network_error"


def run_worker(
    control_url: str,
    worker_id: str | None = None,
    *,
    stop: Event | None = None,
    poll_interval: float = 1,
    heartbeat_interval: float = 10,
    request_timeout: float = 5,
    archive_root: Path | None = None,
    identity_registry: ArchiveReference | dict | None = None,
    provider_config: dict | None = None,
    worker_token: str | None = None,
) -> None:
    """Poll Trading API for prepared-provider jobs bound to the owner registry."""
    from tradingbot.adapters.prepared_provider import ProviderConfig, provider_readiness
    from tradingbot.adapters.tradingagents_worker import configured_runtime
    from tradingbot.security_identity import load_identity_registry

    if archive_root is None or identity_registry is None or provider_config is None:
        raise ValueError("prepared-provider research requires model configuration, archive root and identity registry")
    provider = ProviderConfig.model_validate(provider_config)
    worker_id = worker_id if worker_id is not None else f"research-{uuid4()}"
    if not re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9._-]{0,127}", worker_id):
        raise ValueError("invalid worker identity")
    if not all(
        0 < interval < float("inf")
        for interval in (poll_interval, heartbeat_interval, request_timeout)
    ):
        raise ValueError("worker intervals and request timeout must be finite and positive")
    archive_root = archive_root.resolve(strict=True)
    if not archive_root.is_dir():
        raise ValueError("archive root must be a directory")
    identity_registry = ArchiveReference.model_validate(identity_registry)
    load_identity_registry(archive_root, identity_registry)
    configured_runtime()
    control = ControlClient(control_url, request_timeout, worker_token=worker_token)
    worker = _Worker(
        control,
        worker_id,
        stop if stop is not None else Event(),
        poll_interval,
        heartbeat_interval,
        archive_root,
        identity_registry,
        provider,
        AlertReporter(),
    )
    max_silence = max(30, 2 * max(poll_interval, heartbeat_interval) + request_timeout)

    def check_provider() -> dict[str, str]:
        checks = provider_readiness(provider)
        if provider.llm_provider == "chatgpt" and all(value == "ok" for value in checks.values()):
            # An anonymous read verifies reachability without refreshing credentials or dispatching a model.
            status = https_read_status("api.openai.com", "/v1/models")
            checks["chatgpt_model_api"] = "ok" if status == "http_401" else status
        return checks

    def check() -> dict[str, str]:
        progress = control.last_progress
        if progress is None:
            status = "waiting_for_control_api"
        else:
            status = "ok" if monotonic() - progress <= max_silence else "control_loop_stale"
        return {"control_loop": status} | check_provider()

    with worker_readiness(check):
        worker.run(check_provider)
