"""Run one leased allocator call over identity-bound, locally archived evidence."""

import hashlib
import json
import os
import re
from collections.abc import Callable
from datetime import UTC, datetime, timedelta
from importlib.metadata import version
from pathlib import Path
from threading import Event
from typing import Annotated, Literal, Self, get_args
from urllib.parse import quote
from uuid import UUID, uuid4
from zoneinfo import ZoneInfo

from langchain_core.messages import AIMessage
from langchain_core.outputs import ChatGeneration, LLMResult
from langchain_core.runnables import RunnableLambda
from langsmith import tracing_context
from pydantic import AwareDatetime, Field, ValidationError, model_validator

from tradingbot.adapters.tradingagents_worker import (
    WorkerDiagnostic,
    WorkerEngineError,
    configured_runtime,
    run_engine_bridge,
)
from tradingbot.budget import CallBudget
from tradingbot.contracts import (
    DECIMAL_PATTERN,
    JUPITER_PORTFOLIO_PROFILE,
    AddOnlyCashReserveBPS,
    Contract,
    DecisionBatch,
    FollowUp,
    IntentProposals,
    Money,
    StrategyProfile,
)
from tradingbot.failures import ResearchFailure, ResearchFailureCode
from tradingbot.llm_usage import LLMCall
from tradingbot.operations import https_read_status
from tradingbot.portfolio_trade_risk import TRADE_RISK_WIRE, compare_trade_risk
from tradingbot.prepared_analysis import (
    MARKET_CONTEXT_VERSION,
    PreparedEvidenceTooLarge,
    build_prepared_reports,
    calculate_market_context,
    check_prepared_completion_size,
    prepare_market_input,
)
from tradingbot.research import create_decisions
from tradingbot.research_job import Identifier, IdentityResearchJob
from tradingbot.security_identity import load_identity_snapshot
from tradingbot.snapshots import ArchiveReference
from tradingbot.upstream import UpstreamError

_OPENAI_ENDPOINT = "https://api.openai.com/v1"
_DEFAULT_REQUEST_SECONDS = 60
ReasoningEffort = Literal["none", "minimal", "low", "medium", "high", "xhigh", "max", "provider-default"]


class ProviderConfig(Contract):
    llm_provider: Literal["chatgpt", "openai"]
    deep_think_llm: Identifier
    reasoning_effort: ReasoningEffort | None = None
    request_timeout_seconds: Annotated[int, Field(strict=True, ge=1, le=1_800)] | None = None


class FollowUpParent(Contract):
    decision_id: UUID
    action: Literal["BUY", "ADD", "HOLD", "REDUCE", "SELL"]
    as_of: AwareDatetime
    thesis: Annotated[str, Field(min_length=1, max_length=1024)]
    invalidation_conditions: Annotated[tuple[Annotated[str, Field(max_length=512)], ...], Field(max_length=4)]


class FollowUpArchiveEvent(Contract):
    provider: Literal["yahoo-finance", "sec-edgar"]
    record_id: Identifier
    revision: Annotated[int, Field(ge=1, strict=True)]
    occurred_at: AwareDatetime
    ingested_at: AwareDatetime
    price_usd: Money | None = None


class FollowUpTrigger(FollowUp):
    source: Literal["timer", "jupiter_bid", "session_close", "sec_earnings", "intraday_breakout"] | None = Field(
        default=None, exclude_if=lambda value: value is None,
    )


class FollowUpObservation(Contract):
    parent_job_id: UUID
    expires_at: AwareDatetime
    observed_at: AwareDatetime
    observed_price_usd: Money
    trigger: FollowUpTrigger
    parent_decision: FollowUpParent | None = None
    archive_event: FollowUpArchiveEvent | None = None


class PreparedProviderJob(IdentityResearchJob):
    job_schema_version: Literal["0.3"]
    analysis_mode: Literal["prepared_provider"]
    max_llm_calls: Annotated[int, Field(strict=True, ge=1, le=1)] | None = None
    strategy_profile: StrategyProfile = None
    add_only_cash_reserve_bps: AddOnlyCashReserveBPS = None
    follow_up_observation: FollowUpObservation | None = None

    @model_validator(mode="after")
    def valid_follow_up(self) -> Self:
        observation = self.follow_up_observation
        if observation is None:
            return self
        if (
            self.strategy_profile != JUPITER_PORTFOLIO_PROFILE or len(self.requested_symbols) != 1
            or observation.parent_job_id == self.job_id or observation.observed_price_usd <= 0
            or not self.portfolio.as_of - timedelta(seconds=30) <= observation.observed_at <= self.portfolio.as_of
            or not self.portfolio.as_of < observation.expires_at <= self.portfolio.as_of + timedelta(hours=1)
        ):
            raise ValueError("invalid single-symbol follow-up observation")
        parent, event = observation.parent_decision, observation.archive_event
        if parent is not None and parent.as_of > self.portfolio.as_of:
            raise ValueError("follow-up thesis is newer than the portfolio snapshot")
        kind = observation.trigger.trigger_source
        price, threshold = observation.observed_price_usd, observation.trigger.price_usd
        if kind in {"session_close", "sec_earnings", "intraday_breakout"}:
            if (
                event is None or parent is None
                or not parent.as_of < event.occurred_at <= event.ingested_at <= self.portfolio.as_of
                or kind in {"session_close", "intraday_breakout"} and (
                    event.provider != "yahoo-finance" or event.price_usd is None or event.price_usd <= 0
                )
                or kind == "sec_earnings" and (event.provider != "sec-edgar" or event.price_usd is not None)
            ):
                raise ValueError("follow-up archive event does not match the trigger")
            if event.price_usd is not None:
                price = event.price_usd
        elif event is not None:
            raise ValueError("unexpected archive event for a quote or timer trigger")
        if kind == "intraday_breakout" and (
            parent.action != "HOLD" or self.portfolio.positions or event.record_id != "intraday-breakout"
            or event.occurred_at < self.portfolio.as_of - timedelta(minutes=2)
        ):
            raise ValueError("intraday breakout requires a fresh completed minute and a flat HOLD")
        if threshold is not None and (
            (observation.trigger.price_operator == "at_or_above" and price < threshold)
            or (observation.trigger.price_operator == "at_or_below" and price > threshold)
        ):
            raise ValueError("follow-up observation does not meet the price trigger")
        return self


class _LeasedUsage(CallBudget):
    def __init__(
        self,
        config: ProviderConfig,
        ensure_active: Callable[[], None],
        authorize_call: Callable[[UUID], None],
        record_call: Callable[[LLMCall], None],
    ):
        self._provider = config.llm_provider
        self._model = config.deep_think_llm
        super().__init__(None, fixed_identity=(self._provider, self._model))
        self._ensure_active = ensure_active
        self._authorize_call = authorize_call
        self._record_call = record_call
        self._recorded = Event()

    def on_chat_model_start(self, serialized, messages, *, run_id, **kwargs):
        self._ensure_active()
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
    def __init__(self, config: dict, usage: _LeasedUsage, timeout: float):
        self.config = config
        self.usage = usage
        self.timeout = timeout

    def with_structured_output(self, schema: type[IntentProposals]):
        return RunnableLambda(lambda prompt: self._invoke(schema, prompt))

    def _invoke(self, schema, prompt):
        provider = self.config["llm_provider"]
        request = {
            "provider": provider,
            "model": self.config["deep_think_llm"],
            "system": prompt[0]["content"],
            "prompt": prompt[1]["content"],
            "schema": schema.model_response_schema(),
            "reasoning": self.config["reasoning_effort"],
            "timeout_ms": max(1, int(self.timeout * 1_000)),
            "max_output_tokens": self.config["max_output_tokens"],
        }
        if self.config.get("portfolio_agent"):
            request["portfolio_agent"] = True
        env = {}
        if provider == "chatgpt":
            try:
                request["chatgpt_auth_path"] = str(_chatgpt_auth_file())
            except ValueError:
                raise WorkerDiagnostic("chatgpt_sign_in_required", False) from None
        else:
            try:
                key = _openai_api_key()
            except ValueError:
                raise WorkerDiagnostic("openai_credentials_invalid", False) from None
            if not key:
                raise WorkerDiagnostic("openai_credentials_invalid", False)
            env["OPENAI_API_KEY"] = key

        run_id = uuid4()
        admitted = False

        def authorize(call):
            nonlocal admitted
            if call != {"kind": "authorize_model_call"}:
                raise ValueError("TradingAgents requested an unsupported operation")
            self.usage.on_chat_model_start(None, [], run_id=run_id)
            admitted = True
            return {"authorized": True}

        try:
            result = run_engine_bridge(
                "provider.mjs", request, authorize,
                ensure_active=self.usage._ensure_active, timeout=self.timeout, env=env,
            )
            if not admitted:
                raise RuntimeError("TradingAgents did not request authorization to call the model")
            response = _provider_response(result)
        except Exception as exc:
            if admitted:
                self.usage.on_llm_error(exc, run_id=run_id)
            raise

        self.usage.on_llm_end(response, run_id=run_id)
        try:
            proposal = json.loads(result["text"])
        except (ValueError, RecursionError):
            raise WorkerDiagnostic("provider_invalid_json", True) from None
        try:
            validated = schema.model_validate(proposal)
        except ValidationError:
            raise WorkerDiagnostic("provider_invalid_schema", True) from None
        if any(
            not isinstance(intent["notional_usd"], str)
            or re.fullmatch(DECIMAL_PATTERN, intent["notional_usd"]) is None
            for intent in proposal["intents"]
        ):
            raise WorkerDiagnostic("provider_invalid_schema", True)
        return validated


def _create_model(config: dict, *, callbacks: list, timeout: float):
    (usage,) = callbacks
    return _PreparedProviderModel(config, usage, timeout)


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
            raise ResearchFailure(ResearchFailureCode.ATTEMPT_ENDED)

    ensure_active()
    try:
        job = PreparedProviderJob.model_validate(request)
    except ValidationError as exc:
        raise ResearchFailure(ResearchFailureCode.JOB_INPUT_INVALID) from exc
    if job.identity_registry != owner_identity_registry or job.portfolio.as_of > datetime.now(UTC):
        raise ResearchFailure(ResearchFailureCode.JOB_INPUT_INVALID)
    if job.follow_up_observation is not None:
        attempt_deadline = min(attempt_deadline, job.follow_up_observation.expires_at)
        ensure_active()
    try:
        snapshot = load_identity_snapshot(
            archive_root, job.data_manifest.model_dump(), job.identity_registry, job.portfolio.as_of,
            job.security_bindings, positions=job.portfolio.positions,
        )
        if snapshot.source_mode != "local_archive":
            raise ResearchFailure(ResearchFailureCode.ARCHIVE_UNAVAILABLE)
        observation = job.follow_up_observation
        if observation is not None and observation.archive_event is not None:
            event = observation.archive_event
            matches = [
                row for row in snapshot.records
                if row.symbol == job.requested_symbols[0] and row.provider == event.provider
                and row.record_id == event.record_id and row.revision == event.revision
                and row.ingested_at == event.ingested_at
            ]
            if len(matches) != 1:
                raise ValueError("follow-up archive event is missing from the pinned snapshot")
            row = matches[0]
            if event.provider == "sec-edgar":
                items = row.payload.get("items")
                if isinstance(items, str):
                    items = [item.strip() for item in items.split(",")]
                if (row.kind != "filing" or row.payload.get("form") != "8-K" or not isinstance(items, list)
                    or "2.02" not in items or row.event_time != event.occurred_at):
                    raise ValueError("follow-up event is not an SEC earnings release")
            elif observation.trigger.trigger_source == "intraday_breakout":
                if (row.kind != "bar" or row.event_time != event.occurred_at
                    or row.payload.get("currency") != "USD" or row.payload.get("event_time_basis") != "completed_minute_end"
                    or row.payload.get("price_usd") != event.model_dump(mode="json")["price_usd"]):
                    raise ValueError("follow-up breakout disagrees with the archive")
            elif (row.kind != "bar" or row.record_id != "completed-daily-technical"
                  or row.payload.get("currency") != "USD" or row.payload.get("event_time_basis") != "daily_bar_label"
                  or row.payload.get("session_date") != event.occurred_at.astimezone(
                      ZoneInfo("America/New_York"),
                  ).date().isoformat()
                  or row.payload.get("close") != event.model_dump(mode="json")["price_usd"]):
                raise ValueError("follow-up closing price disagrees with the archive")
        reports = build_prepared_reports(snapshot, job.requested_symbols)
        check_prepared_completion_size(reports)
    except PreparedEvidenceTooLarge as exc:
        raise ResearchFailure(ResearchFailureCode.EVIDENCE_TOO_LARGE) from exc
    except (OSError, ValueError) as exc:
        raise ResearchFailure(ResearchFailureCode.ARCHIVE_UNAVAILABLE) from exc
    try:
        upstream = configured_runtime()
    except UpstreamError as exc:
        raise ResearchFailure(ResearchFailureCode.RUNTIME_UNAVAILABLE) from exc
    reasoning = provider_config.reasoning_effort or os.environ.get(
        "TRADINGAGENTS_OPENAI_REASONING_EFFORT", "provider-default",
    )
    if reasoning not in get_args(ReasoningEffort):
        raise ResearchFailure(ResearchFailureCode.PROVIDER_CONFIG_INVALID)
    config = provider_config.model_dump(exclude_none=True) | {
        "backend_url": _OPENAI_ENDPOINT, "reasoning_effort": reasoning, "llm_max_retries": 0,
        "max_output_tokens": (
            1_500 if provider_config.llm_provider == "openai"
            and job.strategy_profile != JUPITER_PORTFOLIO_PROFILE else 32_000
        ),
    }
    if job.strategy_profile == JUPITER_PORTFOLIO_PROFILE:
        config["portfolio_agent"] = True
    ensure_active()
    market = prepare_market_input(reports, job.portfolio, snapshot)
    try:
        market_context = calculate_market_context(
            market, ensure_active=ensure_active,
            timeout=min(10, (attempt_deadline - datetime.now(UTC)).total_seconds()),
        )
    except WorkerEngineError as exc:
        ensure_active()
        raise ResearchFailure(ResearchFailureCode.RUNTIME_UNAVAILABLE) from exc
    with tracing_context(enabled=False):
        fingerprint = {
            "analysis_mode": job.analysis_mode, "config": config, "decision_presentation": "ru-brief-v2",
            "market_context": MARKET_CONTEXT_VERSION,
        }
        if job.strategy_profile is not None:
            fingerprint["strategy_profile"] = job.strategy_profile
        if job.strategy_profile == JUPITER_PORTFOLIO_PROFILE:
            fingerprint["follow_up"] = "observation-v1" if job.follow_up_observation else "model-hold-v3"
        if job.add_only_cash_reserve_bps is not None:
            fingerprint["add_only_cash_reserve_bps"] = job.add_only_cash_reserve_bps
        config_hash = hashlib.sha256(json.dumps(
            fingerprint,
            sort_keys=True, separators=(",", ":"), allow_nan=False,
        ).encode()).hexdigest()
        usage = _LeasedUsage(provider_config, ensure_active, authorize_call, record_call)
        ensure_active()
        timeout = min(
            provider_config.request_timeout_seconds or _DEFAULT_REQUEST_SECONDS,
            (attempt_deadline - datetime.now(UTC)).total_seconds(),
        )
        model = _create_model(config, callbacks=[usage], timeout=timeout)
        with usage.role("portfolio_allocator"):
            decision = create_decisions(
                model, reports, job.portfolio, strategy_profile=job.strategy_profile,
                add_only_cash_reserve_bps=job.add_only_cash_reserve_bps,
                russian_brief=True,
                prompt_reports=market.reports, market_context=market_context,
                follow_up_observation=(
                    job.follow_up_observation.model_dump(mode="json") if job.follow_up_observation else None
                ),
            )
        usage.require_completed_receipt()
        batch = DecisionBatch.model_validate(
            decision.model_dump() | {"expires_at": min(decision.expires_at, attempt_deadline)}
        )
    ensure_active()
    try:
        trade_risk = compare_trade_risk(
            market, batch.intents, ensure_active=ensure_active,
            timeout=min(10, (attempt_deadline - datetime.now(UTC)).total_seconds()),
        )
    except WorkerEngineError as exc:
        ensure_active()
        raise ResearchFailure(ResearchFailureCode.RUNTIME_UNAVAILABLE) from exc
    ensure_active()
    return {
        "result_schema_version": "0.4",
        "batch": batch.model_dump(mode="json"),
        "reports": reports,
        "metadata": usage.summary() | {
            "source_mode": "prepared_archive_research",
            "alpha_measured": False,
            "intraday_pit_verified": False,
            "portfolio_trade_risk": TRADE_RISK_WIRE.dump_python(trade_risk, mode="json"),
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
