"""Run one leased allocator call over identity-bound, locally archived evidence."""

import hashlib
import json
import os
import re
from collections.abc import Callable
from datetime import UTC, datetime
from importlib.metadata import version
from pathlib import Path
from threading import Event, Lock
from typing import Annotated, Literal, get_args
from urllib.parse import quote
from uuid import UUID, uuid4

from langchain_core.messages import AIMessage
from langchain_core.outputs import ChatGeneration, LLMResult
from langchain_core.runnables import RunnableLambda
from langsmith import tracing_context
from pydantic import Field

from tradingbot.adapters.tradingagents_worker import configured_runtime, run_engine_bridge
from tradingbot.budget import CallBudget, CallBudgetExceeded
from tradingbot.contracts import (
    DECIMAL_PATTERN,
    AddOnlyCashReserveBPS,
    Contract,
    DecisionBatch,
    StrategyProfile,
)
from tradingbot.llm_usage import LLMCall
from tradingbot.operations import https_read_status
from tradingbot.prepared_analysis import build_prepared_reports, check_prepared_completion_size
from tradingbot.research import create_decisions
from tradingbot.research_job import Identifier, IdentityResearchJob
from tradingbot.security_identity import load_identity_snapshot
from tradingbot.snapshots import ArchiveReference

_OPENAI_ENDPOINT = "https://api.openai.com/v1"
_DEFAULT_REQUEST_SECONDS = 60
ReasoningEffort = Literal["none", "minimal", "low", "medium", "high", "xhigh", "max", "provider-default"]


class ProviderConfig(Contract):
    llm_provider: Literal["chatgpt", "openai"]
    deep_think_llm: Identifier
    reasoning_effort: ReasoningEffort | None = None
    request_timeout_seconds: Annotated[int, Field(strict=True, ge=1, le=600)] | None = None


class PreparedProviderJob(IdentityResearchJob):
    job_schema_version: Literal["0.3"]
    analysis_mode: Literal["prepared_provider"]
    max_llm_calls: Annotated[int, Field(strict=True, ge=1, le=1)]
    strategy_profile: StrategyProfile = None
    add_only_cash_reserve_bps: AddOnlyCashReserveBPS = None


class _LeasedBudget(CallBudget):
    def __init__(
        self,
        config: ProviderConfig,
        ensure_active: Callable[[], None],
        authorize_call: Callable[[UUID], None],
        record_call: Callable[[LLMCall], None],
    ):
        self._provider = config.llm_provider
        self._model = config.deep_think_llm
        super().__init__(1, fixed_identity=(self._provider, self._model))
        self._ensure_active = ensure_active
        self._authorize_call = authorize_call
        self._record_call = record_call
        self._admission = Lock()
        self._admitted = False
        self._recorded = Event()

    def on_chat_model_start(self, serialized, messages, *, run_id, **kwargs):
        self._ensure_active()
        with self._admission:
            if self._admitted:
                raise CallBudgetExceeded("prepared-provider research admits one model call")
            self._admitted = True
        self._authorize_call(run_id)
        self._ensure_active()
        super().on_chat_model_start(serialized, messages, run_id=run_id, **kwargs)

    def on_llm_new_token(self, token: str, **kwargs):
        self._ensure_active()

    def _finish(self, run_id, status, response):
        call = super()._finish(run_id, status, response)
        if call is not None:
            # The durable receipt attributes the configured destination. The
            # result carries no price, including for non-standard usage tiers.
            receipt = call.model_copy(update={"provider": self._provider, "model": self._model})
            self._record_call(receipt)
            if status == "completed":
                self._recorded.set()
        return call

    def require_completed_receipt(self) -> None:
        self._ensure_active()
        if not self._recorded.is_set():
            raise RuntimeError("prepared-provider research requires a completed usage receipt")


def _openai_api_key() -> str:
    key = os.environ.get("OPENAI_API_KEY", "").strip()
    path = os.environ.get("OPENAI_API_KEY_FILE")
    if not path:
        return key
    if key:
        raise ValueError("Configure one source for the OpenAI API key")
    try:
        with Path(path).open("rb") as source:
            raw = source.read(1025)
        key = raw.strip().decode("ascii")
    except (OSError, UnicodeError):
        raise ValueError("Invalid OpenAI API key file") from None
    if len(raw) > 1024 or not key or any(not 33 <= ord(char) <= 126 for char in key):
        raise ValueError("Invalid OpenAI API key file")
    return key


def _chatgpt_auth_file() -> Path:
    filename = "chatgpt-auth.json"
    if home := os.environ.get("TRADINGAGENTS_HOME"):
        path = Path(home) / filename
        if not path.is_absolute():
            raise ValueError("TRADINGAGENTS_HOME must be absolute")
    else:
        path = Path.home() / ".tradingagents" / filename
        if not path.exists():
            path = Path.home() / ".tauric" / "tradingagents" / filename
    if not path.is_file():
        raise ValueError("TradingAgents ChatGPT sign-in is missing. Run tradingbot provider-login.")
    return path


def provider_readiness(config: ProviderConfig) -> dict[str, str]:
    if config.llm_provider == "chatgpt":
        try:
            _chatgpt_auth_file()
            local = "ok"
        except ValueError:
            local = "sign_in_required"
        return {
            "chatgpt_auth_file": local,
            "chatgpt_auth_api": https_read_status("auth.openai.com", "/.well-known/jwks.json"),
        }
    try:
        key = _openai_api_key()
    except ValueError:
        key = ""
    model = quote(config.deep_think_llm, safe="")
    return {"openai_model_api": (
        https_read_status("api.openai.com", "/v1/models/" + model, key) if key else "missing_credentials"
    )}


def _provider_response(result: dict) -> LLMResult:
    usage = result.get("usage", {})
    if not isinstance(usage, dict):
        raise ValueError("TradingAgents returned invalid model usage")
    input_tokens, output_tokens = usage.get("inputTokens"), usage.get("outputTokens")
    usage_metadata = None
    # The upstream client uses zero as a placeholder when no usage was reported.
    # This request always has a nonempty prompt and a completed text response.
    if all(type(count) is int and count > 0 for count in (input_tokens, output_tokens)):
        usage_metadata = {
            "input_tokens": input_tokens,
            "output_tokens": output_tokens,
            "total_tokens": input_tokens + output_tokens,
            "input_token_details": {
                target: usage[source]
                for source, target in (("cacheReadTokens", "cache_read"), ("cacheWriteTokens", "cache_creation"))
                if type(usage.get(source)) is int
            },
            "output_token_details": (
                {"reasoning": usage["reasoningTokens"]}
                if type(usage.get("reasoningTokens")) is int else {}
            ),
        }
    return LLMResult(generations=[[ChatGeneration(message=AIMessage(
        content="", usage_metadata=usage_metadata,
    ))]])


class _PreparedProviderModel:
    def __init__(self, config: dict, budget: _LeasedBudget, timeout: float):
        self.config = config
        self.budget = budget
        self.timeout = timeout

    def with_structured_output(self, schema):
        return RunnableLambda(lambda prompt: self._invoke(schema, prompt))

    def _invoke(self, schema, prompt):
        provider = self.config["llm_provider"]
        request = {
            "provider": provider,
            "model": self.config["deep_think_llm"],
            "system": prompt[0]["content"],
            "prompt": prompt[1]["content"],
            "schema": schema.model_json_schema(mode="serialization"),
            "reasoning": self.config["reasoning_effort"],
            "timeout_ms": max(1, int(self.timeout * 1_000)),
            "max_output_tokens": self.config["max_output_tokens"],
        }
        env = {}
        if provider == "chatgpt":
            request["chatgpt_auth_path"] = str(_chatgpt_auth_file())
        elif key := _openai_api_key():
            env["OPENAI_API_KEY"] = key
        else:
            raise ValueError("Set OPENAI_API_KEY_FILE or OPENAI_API_KEY for the selected provider")

        run_id = uuid4()
        admitted = False

        def authorize(call):
            nonlocal admitted
            if call != {"kind": "authorize_model_call"}:
                raise ValueError("TradingAgents requested an unsupported operation")
            self.budget.on_chat_model_start(None, [], run_id=run_id)
            admitted = True
            return {"authorized": True}

        try:
            result = run_engine_bridge(
                "provider.mjs", request, authorize,
                ensure_active=self.budget._ensure_active, timeout=self.timeout, env=env,
            )
            if not admitted:
                raise RuntimeError("TradingAgents did not request authorization to call the model")
            response = _provider_response(result)
        except Exception as exc:
            if admitted:
                self.budget.on_llm_error(exc, run_id=run_id)
            raise

        self.budget.on_llm_end(response, run_id=run_id)
        proposal = json.loads(result["text"])
        validated = schema.model_validate(proposal)
        if any(
            not isinstance(intent["notional_usd"], str)
            or re.fullmatch(DECIMAL_PATTERN, intent["notional_usd"]) is None
            for intent in proposal["intents"]
        ):
            raise ValueError("TradingAgents returned a noncanonical notional")
        return validated


def _create_model(config: dict, *, callbacks: list, timeout: float):
    (budget,) = callbacks
    return _PreparedProviderModel(config, budget, timeout)


def analyze_prepared_provider(
    request: dict,
    attempt: int,
    attempt_deadline: datetime,
    cancelled: Event,
    *,
    archive_root: Path,
    owner_identity_registry: ArchiveReference,
    provider_config: ProviderConfig,
    authorize_call: Callable[[UUID], None],
    record_call: Callable[[LLMCall], None],
) -> dict:
    def ensure_active() -> None:
        if cancelled.is_set() or datetime.now(UTC) >= attempt_deadline:
            raise RuntimeError("prepared-provider research attempt is no longer active")

    ensure_active()
    job = PreparedProviderJob.model_validate(request)
    if job.identity_registry != owner_identity_registry or job.portfolio.as_of > datetime.now(UTC):
        raise ValueError("prepared-provider research requires a current owner-pinned portfolio")
    snapshot = load_identity_snapshot(
        archive_root, job.data_manifest.model_dump(), job.identity_registry, job.portfolio.as_of,
        job.security_bindings, positions=job.portfolio.positions,
    )
    if snapshot.source_mode != "local_archive":
        raise ValueError("prepared-provider research requires a local archive")
    reports = build_prepared_reports(snapshot, job.requested_symbols)
    check_prepared_completion_size(reports)
    upstream = configured_runtime()
    reasoning = provider_config.reasoning_effort or os.environ.get(
        "TRADINGAGENTS_OPENAI_REASONING_EFFORT", "provider-default",
    )
    if reasoning not in get_args(ReasoningEffort):
        raise ValueError("Invalid TRADINGAGENTS_OPENAI_REASONING_EFFORT")
    config = provider_config.model_dump(exclude_none=True) | {
        "backend_url": _OPENAI_ENDPOINT, "reasoning_effort": reasoning, "llm_max_retries": 0,
        "max_output_tokens": 1_500 if provider_config.llm_provider == "openai" else 32_000,
    }
    with tracing_context(enabled=False):
        fingerprint = {
            "analysis_mode": job.analysis_mode, "config": config, "decision_presentation": "ru-brief-v1"
        }
        if job.strategy_profile is not None:
            fingerprint["strategy_profile"] = job.strategy_profile
        if job.add_only_cash_reserve_bps is not None:
            fingerprint["add_only_cash_reserve_bps"] = job.add_only_cash_reserve_bps
        config_hash = hashlib.sha256(json.dumps(
            fingerprint,
            sort_keys=True, separators=(",", ":"), allow_nan=False,
        ).encode()).hexdigest()
        budget = _LeasedBudget(provider_config, ensure_active, authorize_call, record_call)
        ensure_active()
        timeout = min(
            provider_config.request_timeout_seconds or _DEFAULT_REQUEST_SECONDS,
            (attempt_deadline - datetime.now(UTC)).total_seconds(),
        )
        model = _create_model(config, callbacks=[budget], timeout=timeout)
        with budget.role("portfolio_allocator"):
            decision = create_decisions(
                model, reports, job.portfolio, strategy_profile=job.strategy_profile,
                add_only_cash_reserve_bps=job.add_only_cash_reserve_bps,
                russian_brief=True,
            )
        budget.require_completed_receipt()
        batch = DecisionBatch.model_validate(
            decision.model_dump() | {"expires_at": min(decision.expires_at, attempt_deadline)}
        )
    ensure_active()
    return {
        "result_schema_version": "0.4",
        "batch": batch.model_dump(mode="json"),
        "reports": reports,
        "metadata": budget.summary() | {
            "source_mode": "prepared_archive_research",
            "alpha_measured": False,
            "intraday_pit_verified": False,
            "provenance": {
                "job_id": str(job.job_id),
                "attempt": attempt,
                "policy_version": job.policy_version,
                "data_manifest": job.data_manifest.model_dump(mode="json"),
                "worker_version": version("self-custody-ai-trader"),
                "upstream_version": upstream.version,
                "upstream_sha": upstream.commit,
                "config_sha256": config_hash,
                "model_id": provider_config.deep_think_llm,
                "model_provider": provider_config.llm_provider,
                "archive_source_mode": snapshot.source_mode,
                "identity_registry": job.identity_registry.model_dump(mode="json"),
                "security_bindings": [binding.model_dump(mode="json") for binding in job.security_bindings],
                "projected_snapshot_sha256": snapshot.sha256,
            },
        },
    }
