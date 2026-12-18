import hashlib
import json
from datetime import UTC, date, datetime, timedelta
from pathlib import Path
from threading import Event
from uuid import uuid4

import pytest
from mocks import PROPOSALS, MockProvider

from tradingbot import worker
from tradingbot.adapters import prepared_provider
from tradingbot.contracts import PortfolioSnapshot, TradeIntent
from tradingbot.portfolio_trade_risk import compare_trade_risk
from tradingbot.prepared_analysis import (
    build_prepared_reports,
    calculate_market_context,
    prepare_market_input,
)
from tradingbot.security_identity import load_identity_snapshot
from tradingbot.selection import plan_research
from tradingbot.snapshots import ArchiveReference

CONFIG = {"llm_provider": "chatgpt", "deep_think_llm": "gpt-5.4"}
EXAMPLES = Path(__file__).resolve().parents[1] / "examples" / "selection"
pytestmark = pytest.mark.usefixtures("provider_startup_available")


@pytest.mark.parametrize(
    ("auth_outage", "outage_seconds", "expected"),
    [
        (True, 10, []),
        (True, 95, ["chatgpt_auth_unavailable"]),
        (False, 10, []),
    ],
    ids=["transient_auth", "sustained_auth", "transient_model_api"],
)
def test_worker_waits_for_provider_before_claiming(
    tmp_path, monkeypatch, control_server, auth_outage, outage_seconds, expected,
):
    _, registry = prepared_job(tmp_path, "local_archive")
    stop = Event()
    checks = iter((0, outage_seconds, outage_seconds + 1))
    clock = 0
    claim_times = []
    monkeypatch.setattr(worker, "monotonic", lambda: clock)
    monkeypatch.setattr(worker, "_PROVIDER_STARTUP_POLL_SECONDS", 0.001)

    def provider_status(_):
        nonlocal clock
        clock = next(checks)
        return {"chatgpt_auth_api": "connection_failed" if auth_outage and clock <= outage_seconds else "ok"}

    def model_status(host, path):
        assert (host, path) == ("api.openai.com", "/v1/models")
        return "connection_failed" if not auth_outage and clock <= outage_seconds else "http_401"

    monkeypatch.setattr(prepared_provider, "provider_readiness", provider_status)
    monkeypatch.setattr(worker, "https_read_status", model_status)

    def respond(method, path, headers, body):
        if (method, path) == ("GET", "/v1/capabilities"):
            return 200, {
                "research_call_usage": True,
                "research_job_schema_versions": ["0.3"],
                "research_result_schema_versions": ["0.4"],
            }
        assert (method, path) == ("POST", "/v1/research/jobs/claim")
        claim_times.append(clock)
        stop.set()
        return 204, None

    with (
        control_server(respond) as (origin, _),
        control_server(lambda *_: (202, None)) as (outbox, alerts),
    ):
        monkeypatch.setenv("TRADINGBOT_ALERT_URL", outbox + "/v1/operations/alerts")
        monkeypatch.setenv("TRADINGBOT_ALERT_TOKEN", "a" * 32)
        worker.run_worker(
            origin, "provider-test", stop=stop, archive_root=tmp_path,
            identity_registry=registry, provider_config=CONFIG, poll_interval=0.001,
        )

    assert claim_times == [outage_seconds + 1]
    assert [json.loads(body)["code"] for _, _, _, body in alerts] == expected


@pytest.mark.parametrize(
    ("responses", "alert_count"),
    [
        ([(10, None), (11, 204), (45, 503), (46, 204)], 0),
        ([(10, 503), (39, 503), (40, 503), (41, 503), (42, 204)], 1),
    ],
    ids=["transient", "sustained"],
)
def test_worker_retries_same_claim_and_alerts_only_for_sustained_outage(
    tmp_path, monkeypatch, control_server, responses, alert_count,
):
    _, registry = prepared_job(tmp_path, "local_archive")
    stop = Event()
    claim_ids, alert_times = [], []
    clock = 0
    monkeypatch.setattr(worker, "monotonic", lambda: clock)

    def respond(method, path, headers, body):
        nonlocal clock
        if (method, path) == ("GET", "/v1/capabilities"):
            return 200, {
                "research_call_usage": True,
                "research_job_schema_versions": ["0.3"],
                "research_result_schema_versions": ["0.4"],
            }
        assert (method, path) == ("POST", "/v1/research/jobs/claim")
        clock, status = responses[len(claim_ids)]
        claim_ids.append(json.loads(body)["claim_id"])
        if len(claim_ids) == len(responses):
            stop.set()
        return status, None

    def operations(method, path, headers, body):
        alert_times.append(clock)
        return 202, None

    with (
        control_server(respond) as (origin, _),
        control_server(operations) as (outbox, alerts),
    ):
        monkeypatch.setenv("TRADINGBOT_ALERT_URL", outbox + "/v1/operations/alerts")
        monkeypatch.setenv("TRADINGBOT_ALERT_TOKEN", "a" * 32)
        worker.run_worker(
            origin, "provider-test", stop=stop, archive_root=tmp_path,
            identity_registry=registry, provider_config=CONFIG, poll_interval=0.001,
        )

    for i, (_, status) in enumerate(responses[:-1]):
        if status == 204:
            assert claim_ids[i] != claim_ids[i + 1]
        else:
            assert claim_ids[i] == claim_ids[i + 1]
    assert [json.loads(body)["code"] for _, _, _, body in alerts] == ["claim_unavailable"] * alert_count
    assert alert_times == [40] * alert_count


def prepared_job(root, source_mode):
    selection = json.loads((EXAMPLES / "identity-request.json").read_bytes())
    registry = selection["identity_registry"]
    (root / registry["ref"]).write_bytes((EXAMPLES / registry["ref"]).read_bytes())
    manifest = selection["data_manifest"]
    archive = json.loads((EXAMPLES / manifest["ref"]).read_bytes())
    archive["source_mode"] = source_mode
    filing = next(record for record in archive["records"] if record["kind"] == "filing")
    archive["records"].append(filing | {"kind": "news", "record_id": "provider-news"})
    raw = json.dumps(archive).encode()
    (root / manifest["ref"]).write_bytes(raw)
    manifest["sha256"] = hashlib.sha256(raw).hexdigest()
    selection["candidates"] = [candidate for candidate in selection["candidates"] if candidate["symbol"] == "TSLA"]
    job = plan_research(root, selection, trusted_identity_registry=registry)["job"]
    job.pop("max_llm_calls")
    return job | {
        "job_schema_version": "0.3", "analysis_mode": "prepared_provider",
    }, registry


@pytest.mark.parametrize("source", ["session_close", "sec_earnings", "intraday_breakout"])
def test_scoped_follow_up_sends_only_pinned_archive_trigger(tmp_path, monkeypatch, source):
    request, registry = prepared_job(tmp_path, "local_archive")
    binding, = request["security_bindings"]
    registry_path = tmp_path / registry["ref"]
    identities = json.loads(registry_path.read_bytes())
    entry = next(row for row in identities["entries"] if row["security_id"] == binding["security_id"])
    entry["record_providers"] = list(dict.fromkeys([*entry["record_providers"], "yahoo-finance"]))
    entry["sec_cik"] = "0001318605"
    registry_bytes = json.dumps(identities).encode()
    registry_path.write_bytes(registry_bytes)
    registry["sha256"] = hashlib.sha256(registry_bytes).hexdigest()
    request["identity_registry"] = registry

    occurred = datetime(2026, 11, 18, 21, tzinfo=UTC)
    ingested = occurred + timedelta(minutes=2)
    evidence = {"security_id": binding["security_id"]}
    if source == "session_close":
        provider, kind, record_id = "yahoo-finance", "bar", "completed-daily-technical"
        evidence.update(currency="USD", event_time_basis="daily_bar_label", session_date="2026-11-18", close="98.25")
        event_time = occurred - timedelta(hours=16)
        operator, threshold = "at_or_below", "100"
    elif source == "intraday_breakout":
        provider, kind, record_id = "yahoo-finance", "bar", "intraday-breakout"
        evidence.update(currency="USD", event_time_basis="completed_minute_end", price_usd="120.84739685")
        ingested = datetime.now(UTC) - timedelta(seconds=1)
        occurred = ingested.replace(second=0, microsecond=0)
        event_time = occurred
        operator, threshold = None, None
        request["portfolio"]["positions"] = []
    else:
        provider, kind, record_id = "sec-edgar", "filing", "sec-earnings-fixture"
        evidence.update(form="8-K", items="2.02,9.01", cik=entry["sec_cik"])
        event_time = occurred
        operator, threshold = None, None
    archive_path = tmp_path / request["data_manifest"]["ref"]
    archive = json.loads(archive_path.read_bytes())
    archive["records"].append({
        "kind": kind, "provider": provider, "record_id": record_id, "symbol": "TSLA", "revision": 1,
        "event_time": event_time.isoformat(), "available_at": ingested.isoformat(),
        "ingested_at": ingested.isoformat(), "payload": evidence,
    })
    archive_bytes = json.dumps(archive).encode()
    archive_path.write_bytes(archive_bytes)
    request["data_manifest"]["sha256"] = hashlib.sha256(archive_bytes).hexdigest()
    as_of = datetime.now(UTC)
    deadline = as_of + timedelta(minutes=5)
    request["portfolio"]["as_of"] = as_of.isoformat()
    request["strategy_profile"] = "jupiter_portfolio_v1"
    event = {
        "provider": provider, "record_id": record_id, "revision": 1,
        "occurred_at": occurred.isoformat(), "ingested_at": ingested.isoformat(),
    }
    if source == "session_close":
        event["price_usd"] = "98.25"
    elif source == "intraday_breakout":
        event["price_usd"] = "120.84739685"
    request["follow_up_observation"] = {
        "parent_job_id": str(uuid4()), "expires_at": deadline.isoformat(),
        "observed_at": as_of.isoformat(), "observed_price_usd": "105",
        "trigger": {
            "delay_seconds": 25, "interval_seconds": 60, "max_checks": 2, "source": source,
            "price_operator": operator, "price_usd": threshold,
        },
        "parent_decision": {
            "decision_id": str(uuid4()), "action": "HOLD", "as_of": (occurred - timedelta(hours=1)).isoformat(),
            "thesis": "Wait for the evidence", "invalidation_conditions": ["Reassess after publication"],
        },
        "archive_event": event,
    }
    prompt_inputs = []
    receipts = []
    monkeypatch.setenv("OPENAI_API_KEY", "fixture-provider-token")

    def provider_boundary(entrypoint, request, authorize, **_kwargs):
        assert entrypoint == "provider.mjs"
        prompt_inputs.append(json.loads(request["prompt"]))
        assert authorize({"kind": "authorize_model_call"}) == {"authorized": True}
        intent = PROPOSALS["intents"][0] | {
            "action": "HOLD", "notional_usd": "0", "confidence": None, "expected_return_pct": None,
            "follow_up": None,
        }
        return {"text": json.dumps({"intents": [intent]}), "usage": {"inputTokens": 80, "outputTokens": 50}}

    monkeypatch.setattr(prepared_provider, "run_engine_bridge", provider_boundary)
    options = dict(
        archive_root=tmp_path, owner_identity_registry=ArchiveReference.model_validate(registry),
        provider_config=prepared_provider.ProviderConfig.model_validate(CONFIG | {"llm_provider": "openai"}),
        authorize_call=lambda _call_id: None, record_call=receipts.append,
    )
    result = prepared_provider.analyze_prepared_provider(request, 1, deadline, Event(), **options)
    assert result["batch"]["intents"][0]["action"] == "HOLD"
    assert len(receipts) == len(prompt_inputs) == 1
    observation = prompt_inputs[0]["follow_up_observation"]
    assert observation["parent_decision"]["thesis"] == "Wait for the evidence"
    assert observation["archive_event"]["record_id"] == record_id
    assert observation["observed_price_usd"] == "105"
    if source == "session_close":
        assert observation["archive_event"]["price_usd"] == "98.25"

    event["revision"] = 2
    with pytest.raises(prepared_provider.ResearchFailure) as failure:
        prepared_provider.analyze_prepared_provider(request, 1, deadline, Event(), **options)
    assert failure.value.code == prepared_provider.ResearchFailureCode.ARCHIVE_UNAVAILABLE
    assert len(prompt_inputs) == 1


def archive_adjusted_closes(root, job, registry):
    registry_path = root / registry["ref"]
    registry_doc = json.loads(registry_path.read_bytes())
    entry = next(entry for entry in registry_doc["entries"] if entry["symbol"] == "TSLA")
    entry["record_providers"].append("yahoo-finance")
    entry["effective_at"] = "2026-10-15T00:00:00Z"
    raw = json.dumps(registry_doc).encode()
    registry_path.write_bytes(raw)
    registry = registry | {"sha256": hashlib.sha256(raw).hexdigest()}
    job["identity_registry"] = registry

    manifest = job["data_manifest"]
    archive_path = root / manifest["ref"]
    archive = json.loads(archive_path.read_bytes())
    listing = next(row for row in archive["records"] if row["record_id"] == "fixture-current-listed")
    listing["payload"]["effective_at"] = "2026-10-18T00:00:00Z"
    days = [date(2026, 11, 17) - timedelta(days=i) for i in reversed(range(31))]
    closes = [
        [day.isoformat(), f"{100 + i + (-1)**i * 3}.00000000"]
        for i, day in enumerate(day for day in days if day.weekday() < 5)
    ]
    technical = {
        "kind": "bar", "symbol": "TSLA", "provider": "yahoo-finance",
        "record_id": "completed-daily-technical", "revision": 1,
        "event_time": "2026-11-17T05:00:00Z", "available_at": "2026-11-17T21:00:00Z",
        "ingested_at": "2026-11-18T09:00:00Z",
        "payload": {
            "security_id": entry["security_id"], "currency": "USD", "price_basis": "raw",
            "close": "123.00", "session_date": "2026-11-17", "event_time_basis": "daily_bar_label",
            "yahoo_adjusted_closes": [["2026-10-16", "1.00000000"], *closes],
            "earnings_calendar": {"status": "provider_estimate", "dates": ["2026-11-19", "2026-11-21"]},
        },
    }
    archive["records"].extend([technical, technical | {"revision": 2, "ingested_at": "2026-11-18T11:00:00Z"}])
    archive["records"].append({
        "kind": "bar", "symbol": "TSLA", "provider": "yahoo-finance", "record_id": "market-price", "revision": 1,
        "event_time": "2026-11-17T21:00:00Z", "available_at": "2026-11-18T09:59:05Z",
        "ingested_at": "2026-11-18T09:59:05Z",
        "payload": {
            "security_id": entry["security_id"], "currency": "USD", "price_usd": "123.00",
            "quote_type": "regular_market_last_trade", "session": "pre",
            "session_bounds": {"pre": ["2026-11-18T09:00:00Z", "2026-11-18T14:30:00Z"]},
            "extended_hours_minute": {"session": "pre", "price_usd": "127.50", "observed_at": "2026-11-18T09:59:00Z"},
        },
    })
    archive["records"].append(technical | {
        "kind": "macro", "symbol": None, "record_id": "market-benchmark-spy",
        "payload": {
            "benchmark": "SPY", "currency": "USD", "session_date": "2026-11-17",
            "event_time_basis": "daily_bar_label", "yahoo_adjusted_closes": closes,
        },
    })
    raw = json.dumps(archive).encode()
    archive_path.write_bytes(raw)
    job["data_manifest"] = manifest | {"sha256": hashlib.sha256(raw).hexdigest()}
    return registry


def test_archived_portfolio_risk_uses_all_positions_at_snapshot_weights(tmp_path):
    job, registry = prepared_job(tmp_path, "local_archive")
    registry = archive_adjusted_closes(tmp_path, job, registry)
    book = PortfolioSnapshot.model_validate(job["portfolio"] | {
        "positions": [{"symbol": "TSLA", "instrument_id": "fixture:TSLA",
                       "quantity": "9", "mark_price_usd": "100"}],
    })
    snapshot = load_identity_snapshot(
        tmp_path, job["data_manifest"], registry, book.as_of,
        job["security_bindings"], positions=book.positions,
    )
    reports = build_prepared_reports(snapshot, ["TSLA"])
    market = prepare_market_input(reports, book, snapshot)
    context = calculate_market_context(market, ensure_active=lambda: None, timeout=10)
    risk = context["portfolio"]
    assert risk["status"] == "available"
    assert risk["holdings"] == [
        {"label": "TSLA", "weight": 0.5, "variance_share_pct": 100},
        {"label": "cash", "weight": 0.5, "variance_share_pct": 0},
    ]
    assert risk["annualized_volatility_pct"] == pytest.approx(
        context["instruments"]["TSLA"]["annualized_volatility_pct"] / 2, abs=0.01,
    )
    sale = TradeIntent.model_validate(PROPOSALS["intents"][0] | {
        "decision_id": uuid4(), "action": "SELL", "notional_usd": "900",
    })
    comparison = compare_trade_risk(market, (sale,), ensure_active=lambda: None, timeout=10)
    assert comparison.status == "available"
    assert comparison.before.annualized_volatility_pct == risk["annualized_volatility_pct"]
    assert comparison.after.annualized_volatility_pct == 0
    assert comparison.after.max_drawdown_pct == 0

    book_with_uncovered_position = PortfolioSnapshot.model_validate(book.model_dump(mode="json") | {
        "positions": [*book.model_dump(mode="json")["positions"],
                      {"symbol": "NVDA", "instrument_id": "fixture:NVDA",
                       "quantity": "1", "mark_price_usd": "100"}],
    })
    market = prepare_market_input(reports, book_with_uncovered_position, snapshot)
    context = calculate_market_context(market, ensure_active=lambda: None, timeout=10)
    assert context["portfolio"] == {"status": "missing_position_history", "symbols": ["NVDA"]}


def test_provider_completion_http_success(control_server):
    report = {"reports": {"TSLA": {"news_report": "<quoted evidence>" * 40000}}}
    submitted = json.dumps(report).encode()
    job = str(uuid4())
    receipt = {"job_id": job, "result": report}

    def respond(method, path, headers, body):
        return 201 if path.endswith("/complete") else 200, receipt

    with control_server(respond) as (origin, requests):
        client = worker.ControlClient(origin, 2)
        assert client.post(f"{job}/complete", submitted, (201,)) == receipt
        with pytest.raises(ValueError, match="body limit"):
            client.post(f"{job}/heartbeat", submitted, (200,))
        with pytest.raises(worker.ControlError, match="response unavailable"):
            client.get("/v1/capabilities")

    assert [(method, path, body) for method, path, _, body in requests] == [
        ("POST", f"/v1/research/jobs/{job}/complete", submitted),
        ("GET", "/v1/capabilities", b""),
    ]


@pytest.mark.parametrize(
    ("denial", "strategy_profile", "adjusted_history"),
    [(None, None, False), (None, None, True), (None, "swing_3d_v1", False),
     (None, "swing_3d_early_entry_v1", False), ("auth_unavailable", None, False), ("permit", None, False),
     ("budget", None, False), ("usage", None, False), ("synthetic", None, False),
     ("bad_request", None, False)],
)
def test_opt_in_worker_publishes_real_model_boundary_only_after_durable_permit_and_usage(
    tmp_path, monkeypatch, control_server, caplog, denial, strategy_profile, adjusted_history,
):
    request, registry = prepared_job(
        tmp_path, "synthetic_fixture" if denial == "synthetic" else "local_archive"
    )
    if strategy_profile is not None:
        request["strategy_profile"] = strategy_profile
    if adjusted_history:
        registry = archive_adjusted_closes(tmp_path, request, registry)
    stop = Event()
    lease_token = str(uuid4())
    deadline = datetime.now(UTC) + timedelta(seconds=30)
    lease = {
        "job_id": request["job_id"], "worker_id": "provider-test", "status": "leased",
        "lease_token": lease_token, "attempt": 1, "lease_expires_at": deadline.isoformat(),
        "attempt_deadline": deadline.isoformat(),
    }
    events, results = [], []
    permit = None
    failure_reports = []

    def observe_request(prompt):
        assert events == ["claim", "heartbeat", "authorize-call"]
        events.append("model")
        assert prompt["portfolio"] == request["portfolio"]
        records = [
            row for text in prompt["reports"]["TSLA"].values()
            for row in json.loads(text)["records"]
        ]
        assert all(row["payload"]["security_id"] == "fixture-current" for row in records)
        risk = prompt["market_context"]
        assert risk["portfolio"] == {"status": "cash_only"}
        assert all("yahoo_adjusted_closes" not in row["payload"] for row in records)
        assert "benchmark" not in json.loads(prompt["reports"]["TSLA"]["market_report"])
        instrument_risk = risk["instruments"]["TSLA"]
        if adjusted_history:
            market_report = json.loads(prompt["reports"]["TSLA"]["market_report"])
            assert market_report["current_equity_price"] == {
                "status": "available", "session": "pre", "currency": "USD", "price_usd": "127.50",
                "basis": "completed_minute_close", "observed_at": "2026-11-18T09:59:00+00:00",
            }
            assert instrument_risk["status"] == "available"
            assert instrument_risk["from"] == "2026-10-19"
            assert instrument_risk["to"] == "2026-11-17"
            assert instrument_risk["returns"] == 21
            assert instrument_risk["annualized_volatility_pct"] > 0
            assert instrument_risk["max_drawdown_pct"] < 0
            assert risk["benchmark"]["symbol"] == "SPY" and risk["benchmark"]["returns"] == 21
            assert risk["earnings_calendar"]["TSLA"] == {
                "status": "provider_estimate", "dates": ["2026-11-19", "2026-11-21"],
                "observed_at": "2026-11-18T09:00:00Z",
            }
        else:
            assert instrument_risk == {"status": "adjusted_history_unavailable"}
            assert risk["benchmark"]["status"] == "adjusted_history_unavailable"
            assert risk["earnings_calendar"]["TSLA"] == {"status": "unavailable"}
        if denial == "bad_request":
            raise prepared_provider.WorkerDiagnostic(
                "provider_http_error", True, 400,
                provider_error={"code": "invalid_json_schema", "parameter": "text.format.schema"},
            )

    class RussianBriefProvider(MockProvider):
        def _generate(self, messages, stop=None, run_manager=None, **kwargs):
            assert "Write the thesis and invalidation conditions in Russian" in messages[0].content
            assert "first element of thesis" in messages[0].content
            assert "Start directly with the main evidence-based reason" in messages[0].content
            assert "The heading already shows the ticker and action" in messages[0].content
            assert "For HOLD on an unheld symbol, name the concrete missing confirmation" in messages[0].content
            if strategy_profile is not None:
                assert "supported price setup or catalyst over 1–72 hours" in messages[0].content
            early_entry = "before a completed-session close or an intraday volume confirmation"
            assert (early_entry in messages[0].content) == (strategy_profile == "swing_3d_early_entry_v1")
            return super()._generate(messages, stop, run_manager, **kwargs)

    def make_model(config, *, callbacks, timeout):
        assert config["llm_provider"] == "chatgpt"
        assert config["deep_think_llm"] == "gpt-5.4"
        assert config["backend_url"] == "https://api.openai.com/v1"
        assert config["llm_max_retries"] == 0
        assert 0 < timeout <= 30
        if denial == "auth_unavailable":
            raise prepared_provider.WorkerDiagnostic("chatgpt_auth_unavailable", False)
        return RussianBriefProvider(callbacks=callbacks, observe_request=observe_request)

    def respond(method, endpoint, headers, body):
        nonlocal permit
        if method == "GET" and endpoint == "/v1/capabilities":
            return 200, {
                "research_call_usage": True,
                "research_job_schema_versions": ["0.3"],
                "research_result_schema_versions": ["0.4"],
                "research_attempt_reporting": denial == "bad_request",
            }
        payload = json.loads(body)
        route = endpoint.split("/")[-1]
        claim_count = events.count("claim")
        if route == "claim" and claim_count >= (2 if denial == "auth_unavailable" else 1):
            stop.set()
            return 204, None
        events.append(route)
        if route == "claim":
            assert payload == {
                "worker_id": "provider-test", "claim_id": payload["claim_id"],
                "identity_registry_sha256": registry["sha256"],
                "analysis_mode": "prepared_provider",
            } | ({"attempt_reporting": "v1"} if denial == "bad_request" else {})
            lease["claim_id"] = payload["claim_id"]
            lease["attempt"] = 5 if denial == "bad_request" else claim_count + 1
            return 200, lease | {"request": request}
        assert payload["lease_token"] == lease_token
        if route == "heartbeat":
            return 200, lease
        if route == "authorize-call":
            if denial == "permit":
                return 409, {}
            if denial == "budget":
                return 422, {"error": "budget_exhausted"}
            permit = {"job_id": request["job_id"], "attempt": lease["attempt"], "call_id": payload["call_id"]}
            return 201, permit
        if route == "record-call":
            assert payload["call_usage_schema_version"] == "0.2"
            call = payload["call"]
            assert call["run_id"] == permit["call_id"]
            assert (call["provider"], call["model"], call["role"]) == (
                "chatgpt", "gpt-5.4", "portfolio_allocator",
            )
            if denial == "bad_request":
                assert (call["status"], call["input_tokens"], call["output_tokens"]) == ("failed", None, None)
            else:
                assert (call["status"], call["input_tokens"], call["output_tokens"]) == ("completed", 80, 240)
            if denial == "usage":
                return 409, {}
            return 201, permit | {"recorded_at": datetime.now(UTC).isoformat()}
        if route == "fail-attempt":
            failure_reports.append(payload)
            return (503 if len(failure_reports) == 1 else 204), None
        assert route == "complete"
        result = {key: val for key, val in payload.items() if key not in {"worker_id", "lease_token"}}
        results.append(result)
        return 201, {
            "job_id": request["job_id"], "status": "completed", "attempt": 1,
            "completed_at": datetime.now(UTC).isoformat(), "result": result,
        }

    monkeypatch.setenv("TRADINGAGENTS_DEEP_THINK_PROVIDER", "anthropic")
    monkeypatch.setenv("TRADINGAGENTS_DEEP_THINK_BACKEND_URL", "https://unused.invalid")
    monkeypatch.setattr(prepared_provider, "_create_model", make_model)

    def operations(method, path, headers, body):
        return 202, None

    with control_server(respond) as (origin, _), control_server(operations) as (outbox, alerts):
        monkeypatch.setenv("TRADINGBOT_ALERT_URL", outbox + "/v1/operations/alerts")
        monkeypatch.setenv("TRADINGBOT_ALERT_TOKEN", "a" * 32)
        worker.run_worker(
            origin, "provider-test", stop=stop, archive_root=tmp_path,
            identity_registry=registry, provider_config=CONFIG, poll_interval=0.001,
        )
    expected = ["claim", "heartbeat"]
    if denial == "bad_request":
        assert events == expected + ["authorize-call", "model", "record-call", "fail-attempt", "fail-attempt"]
        assert failure_reports == [{
            "worker_id": "provider-test", "lease_token": lease_token, "code": "provider_bad_request_invalid_json_schema",
        }] * 2
        assert "attempt=5" in caplog.text
        assert "http_status=400 code=provider_bad_request_invalid_json_schema" in caplog.text
        assert "provider_parameter=text.format.schema" in caplog.text
        assert not alerts and not results
        return
    if denial == "auth_unavailable":
        assert events == expected * 2
        assert not results
        assert [json.loads(alert[3]) for alert in alerts] == [{
            "schema_version": "1", "source": "research-worker",
            "code": "chatgpt_auth_unavailable", "reference": request["job_id"],
        }] * 2
        assert caplog.text.count("code=chatgpt_auth_unavailable") == 2
        return
    if denial != "synthetic":
        expected.append("authorize-call")
    if denial in {None, "usage"}:
        expected += ["model", "record-call"]
    if denial is None:
        expected.append("complete")
    assert events == expected
    if denial is not None:
        assert not results
        if denial == "budget":
            assert "operation=authorize-call http_status=422" in caplog.text
            assert "research_call_budget_denied" in caplog.text
            assert not alerts
        else:
            expected_code = {
                "synthetic": "research_archive_unavailable",
                "permit": "research_authorize_call_refused",
                "usage": "research_record_call_refused",
            }[denial]
            assert len(alerts) == 1
            assert json.loads(alerts[0][3]) == {
                "schema_version": "1", "source": "research-worker",
                "code": expected_code, "reference": request["job_id"] + ":1",
            }
        if denial in ("permit", "usage"):
            operation = "authorize-call" if denial == "permit" else "record-call"
            assert f"operation={operation} http_status=409" in caplog.text
        return

    result, = results
    assert result["result_schema_version"] == "0.4"
    assert result["batch"]["intents"][0]["action"] == "BUY"
    assert datetime.fromisoformat(result["batch"]["expires_at"]) <= deadline
    assert set(result["reports"]["TSLA"]) == {"market_report", "fundamentals_report", "news_report"}
    if adjusted_history:
        market_report = result["reports"]["TSLA"]["market_report"]
        saved_market = json.loads(market_report)
        technical, = [row for row in saved_market["records"] if row["record_id"] == "completed-daily-technical"]
        assert technical["revision"] == 1 and len(technical["payload"]["yahoo_adjusted_closes"]) == 23
        assert saved_market["current_equity_price"]["price_usd"] == "127.50"
        assert result["batch"]["evidence_hashes"]["TSLA:market_report"] == hashlib.sha256(market_report.encode()).hexdigest()
        assert saved_market["benchmark"]["payload"]["benchmark"] == "SPY"
    metadata = result["metadata"]
    comparison = metadata["portfolio_trade_risk"]
    if adjusted_history:
        assert comparison["status"] == "available"
        assert (comparison["from_date"], comparison["to_date"], comparison["returns"]) == (
            "2026-10-19", "2026-11-17", 21,
        )
        assert comparison["before"] == {"annualized_volatility_pct": 0, "max_drawdown_pct": 0}
        assert comparison["after"]["annualized_volatility_pct"] == pytest.approx(
            89.5 * float(PROPOSALS["intents"][0]["notional_usd"]) / 900, abs=0.01,
        )
        assert comparison["after"]["max_drawdown_pct"] < 0
    else:
        assert comparison == {"status": "missing_position_history", "symbols": ["TSLA"]}
    assert metadata["source_mode"] == "prepared_archive_research"
    assert (metadata["llm_calls"], metadata["missing_usage_calls"], metadata["usd_cost"]) == (1, 0, None)
    proof = metadata["provenance"]
    assert proof["archive_source_mode"] == "local_archive"
    assert proof["model_provider"] == "chatgpt"
    assert proof["model_id"] == "gpt-5.4"
    assert proof["security_bindings"] == request["security_bindings"]


@pytest.mark.parametrize(
    ("provider", "failure", "compose_default", "key_file", "portfolio", "action"),
    [
        ("chatgpt", None, True, False, False, "BUY"),
        ("chatgpt", None, False, False, False, "BUY"),
        ("openai", None, False, False, False, "HOLD"),
        ("openai", None, False, True, False, "BUY"),
        ("chatgpt", "model_401", False, False, False, "BUY"),
        ("chatgpt", "keys_network_once", False, False, False, "BUY"),
        ("chatgpt", "keys_403_once", False, False, True, "BUY"),
        ("chatgpt", "keys_403", False, False, True, "BUY"),
        ("chatgpt", "refresh_400", False, False, False, "BUY"),
        ("chatgpt", "refresh_network", False, False, False, "BUY"),
        ("chatgpt", "model_network", False, False, False, "BUY"),
        ("openai", "model_429", False, False, False, "BUY"),
        ("chatgpt", "model_400_schema", False, False, True, "BUY"),
        ("chatgpt", "model_400_unsupported_parameter", False, False, True, "BUY"),
        ("openai", "model_400_non_json", False, False, False, "BUY"),
        ("openai", "model_400_unknown", False, False, False, "BUY"),
        ("chatgpt", "model_400_oversized", False, False, True, "BUY"),
        ("openai", "invalid_json", False, False, False, "BUY"),
        ("chatgpt", None, True, False, True, "BUY"),
        ("chatgpt", None, False, False, True, "HOLD"),
        ("openai", None, False, False, True, "HOLD"),
        ("chatgpt", None, False, False, True, "ADD"),
        ("chatgpt", None, False, False, True, "SELL"),
        ("chatgpt", None, False, False, True, "REDUCE"),
        ("chatgpt", "null_forecast", False, False, True, "REDUCE"),
        ("openai", "invalid_json", False, False, True, "BUY"),
    ],
)
def test_native_tradingagents_provider_dispatches_at_most_once(
    tmp_path, monkeypatch, provider, failure, compose_default, key_file, portfolio, action,
):
    request, registry = prepared_job(tmp_path, "local_archive")
    if portfolio:
        request["strategy_profile"] = "jupiter_portfolio_v1"
    if compose_default:
        path = Path(__file__).resolve().parents[3] / "deploy" / "research" / "provider-config.json"
        config = worker.load_provider_config(path)
    else:
        config = CONFIG | {"llm_provider": provider}
    model = "gpt-6.3-astra" if compose_default else "gpt-5.4"
    effort = "max" if compose_default else "medium"
    events = []
    credential = "synthetic-test-provider-token"
    keys_recover = failure in {"keys_network_once", "keys_403_once"}
    renew_before_dispatch = keys_recover or failure in {"keys_403", "refresh_400", "refresh_network"}
    auth_file = tmp_path / "chatgpt-auth.json"
    auth_file.write_text(
        json.dumps({
            "account": {"client_id": "test-client", "subject": "test-subject"},
            "tokens": {
                "access_token": credential,
                "refresh_token": "fixture-refresh-token",
                "expires_at": datetime.now(UTC).timestamp() + (-60 if renew_before_dispatch else 3600),
                "scopes": ["chatgpt.tokens.use.direct"],
            },
        }), encoding="utf-8",
    )
    auth_file.chmod(0o600)
    monkeypatch.setenv("TRADINGAGENTS_HOME", str(tmp_path))
    if key_file:
        path = tmp_path / "openai-key"
        path.write_text(credential + "\n", encoding="ascii")
        monkeypatch.delenv("OPENAI_API_KEY", raising=False)
        monkeypatch.setenv("OPENAI_API_KEY_FILE", str(path))
    else:
        monkeypatch.delenv("OPENAI_API_KEY_FILE", raising=False)
        monkeypatch.setenv("OPENAI_API_KEY", credential)
    monkeypatch.setenv("TRADINGAGENTS_OPENAI_REASONING_EFFORT", "medium")
    sent = tmp_path / "provider-dispatched"
    response_format = tmp_path / "provider-response-format.json"
    is_scoped_follow_up = portfolio and action == "HOLD" and provider == "openai"
    held = portfolio and (action in {"ADD", "REDUCE", "SELL"} or is_scoped_follow_up)
    if held:
        request["portfolio"]["positions"] = [{
            "symbol": "TSLA", "instrument_id": "fixture:TSLA",
            "quantity": "1", "mark_price_usd": "110",
        }]
    review_hours = 24 if (portfolio and action == "BUY") or (held and action != "SELL") else None
    follow_up_plan = {
        "delay_seconds": 137, "interval_seconds": 23, "max_checks": 73,
        "price_operator": "at_or_below", "price_usd": "105.25", "source": "jupiter_bid",
    }
    follow_up = follow_up_plan if portfolio and action == "HOLD" and not is_scoped_follow_up else None
    hold_watch = None
    if follow_up is not None:
        follow_up = {
            "delay_seconds": 47, "interval_seconds": 60, "max_checks": 4,
            "price_operator": None, "price_usd": None, "source": "intraday_breakout",
        }
        hold_watch = {"rank": 1, "expires_after_seconds": 420, "confirmation": "Breakout confirmed in a completed minute"}
    observation_expiry = None
    if is_scoped_follow_up:
        at = datetime.now(UTC)
        observation_expiry = at + timedelta(minutes=10)
        request["portfolio"]["as_of"] = at.isoformat()
        request["follow_up_observation"] = {
            "parent_job_id": str(uuid4()), "expires_at": observation_expiry.isoformat(),
            "observed_at": at.isoformat(), "observed_price_usd": "105.25", "trigger": follow_up_plan,
            "parent_decision": {
                "decision_id": str(uuid4()), "action": "HOLD", "as_of": (at - timedelta(minutes=1)).isoformat(),
                "thesis": "Wait for the original trigger", "invalidation_conditions": ["Reassess below the reference"],
            },
        }
    fixture = PROPOSALS["intents"][0]
    proposals = {"intents": [fixture | {
        "action": action,
        "notional_usd": {"HOLD": "0", "ADD": "40", "SELL": "110", "REDUCE": "50"}.get(action, "100"),
        "confidence": None if action == "HOLD" else 0.8,
        "expected_return_pct": None if failure == "null_forecast" else {
            "BUY": 6.0, "ADD": 0, "HOLD": None, "SELL": -4.0, "REDUCE": -2.0,
        }[action],
        "horizon": fixture["horizon"] | {"review_after_hours": review_hours},
        "evidence_ids": [] if action == "HOLD" and hold_watch is None else fixture["evidence_ids"],
        "follow_up": follow_up,
        "hold_watch": hold_watch,
    }]}
    sse = "".join(f"data: {json.dumps(event)}\n\n" for event in [
        {"type": "response.output_item.added", "output_index": 0,
         "item": {"id": "msg_fixture", "type": "message"}},
        {"type": "response.output_text.delta", "item_id": "msg_fixture",
         "output_index": 0, "delta": credential if failure == "invalid_json" else json.dumps(proposals)},
        {"type": "response.completed", "response": {
            "usage": {"input_tokens": 80, "output_tokens": 240, "total_tokens": 320,
                      "input_tokens_details": {"cached_tokens": 10},
                      "output_tokens_details": {"reasoning_tokens": 5}},
        }},
    ])
    preload = tmp_path / "provider-fixture.mjs"
    preload.write_text(f"""
import assert from "node:assert/strict";
import {{ appendFileSync, writeFileSync }} from "node:fs";
const failure = {json.dumps(failure)};
const renewBeforeDispatch = {json.dumps(renew_before_dispatch)};
const authFailure = renewBeforeDispatch || failure === "model_401";
let keyRequests = 0;
const record = (operation) => appendFileSync({json.dumps(str(sent))}, operation + "\\n");
const setTimeoutOriginal = globalThis.setTimeout;
let configuredWatchdog = false;
if ({json.dumps(compose_default)}) {{
    globalThis.setTimeout = (callback, delay, ...args) => {{
        if (delay === 1800000) configuredWatchdog = true;
        return setTimeoutOriginal(callback, delay, ...args);
    }};
}}
globalThis.fetch = async (input, init) => {{
    if (authFailure && String(input) === "https://auth.openai.com/.well-known/jwks.json") {{
        record("keys");
        if (++keyRequests === 1 && failure === "keys_network_once") throw new TypeError("network reset");
        if (failure === "keys_403" || (failure === "keys_403_once" && keyRequests === 1)) {{
            return new Response("Forbidden", {{ status: 403 }});
        }}
        return Response.json({{ keys: [{{ kty: "RSA", kid: "fixture", n: "AQ", e: "AQAB" }}] }});
    }}
    if (authFailure && String(input) === "https://auth.openai.com/api/accounts/oauth/token") {{
        record("refresh");
        assert.equal(init.body.get("grant_type"), "refresh_token");
        if (failure === "refresh_network") throw new TypeError("network reset");
        if (failure === "refresh_400") return Response.json({{
            error: "invalid_grant", error_description: {json.dumps(credential)},
        }}, {{ status: 400 }});
        return Response.json({{ access_token: "fixture-renewed-access", expires_in: 3600 }});
    }}
    assert.equal(String(input), "https://api.openai.com/v1/responses");
    if ({json.dumps(compose_default)}) assert.equal(configuredWatchdog, true);
    assert.equal(init.method, "POST");
    assert.equal(new Headers(init.headers).get("authorization"),
        renewBeforeDispatch ? "Bearer fixture-renewed-access" : {json.dumps(f'Bearer {credential}')});
    const body = JSON.parse(init.body);
    assert.equal(body.model, {json.dumps(model)});
    assert.equal(body.reasoning.effort, {json.dumps(effort)});
    assert.equal(body.stream, true);
    assert.equal(body.store, false);
    writeFileSync({json.dumps(str(response_format))}, JSON.stringify(body.text.format));
    assert.equal(body.input[0].role, "developer");
    assert.equal(body.input[1].role, "user");
    assert.match(JSON.stringify(body.input[0]), /BUY, ADD, SELL and REDUCE require/);
    if ({json.dumps(portfolio)}) assert.match(JSON.stringify(body.input[0]), /Choose at most one non-HOLD intent/);
    if ({json.dumps(portfolio and not is_scoped_follow_up)}) {{
        assert.match(JSON.stringify(body.input[0]), /must provide a non-null follow_up/);
        assert.match(JSON.stringify(body.input[0]), /invalidation_conditions alone never schedule a check/);
        assert.match(JSON.stringify(body.input[0]), /from result completion/);
        assert.match(JSON.stringify(body.input[0]), /recheck the remaining conditions in the new analysis/);
    }}
    if ({json.dumps(is_scoped_follow_up)}) {{
        assert.match(JSON.stringify(body.input[1]), /follow_up_observation/);
        assert.match(JSON.stringify(body.input[1]), /Wait for the original trigger/);
        assert.ok(JSON.stringify(body.input[1]).includes("105.25"));
    }}
    record("model");
    if (failure === "model_network") throw new TypeError("network reset");
    if (failure === "model_401") return Response.json({{}}, {{ status: 401 }});
    if (failure === "model_429") return Response.json({{
        error: {{ message: {json.dumps(credential)}, code: "rate_limit_exceeded" }},
    }}, {{ status: 429 }});
    if (failure === "model_400_schema") return Response.json({{
        error: {{ message: {json.dumps(credential)}, code: "invalid_json_schema",
            type: "invalid_request_error", param: "text.format.schema" }},
    }}, {{ status: 400, headers: {{ "x-request-id": "req_abcdef0123456789abcdef0123456789" }} }});
    if (failure === "model_400_unknown") return Response.json({{
        error: {{ message: {json.dumps(credential)}, code: {json.dumps(credential)},
            type: {json.dumps(credential)}, param: "input.fixture_secret" }},
    }}, {{ status: 400, headers: {{ "x-request-id": {json.dumps(credential)} }} }});
    if (failure === "model_400_unsupported_parameter") return Response.json({{
        detail: "Unsupported parameter: 'temperature'. " + {json.dumps(credential)},
    }}, {{ status: 400 }});
    if (failure === "model_400_non_json") return new Response({json.dumps(credential)}, {{ status: 400 }});
    if (failure === "model_400_oversized") return Response.json({{
        error: {{ message: "x".repeat(20000), code: "invalid_json_schema" }},
    }}, {{ status: 400, headers: {{ "x-request-id": "req_abcdef0123456789abcdef0123456789" }} }});
    return new Response({json.dumps(sse)}, {{ headers: {{ "Content-Type": "text/event-stream" }} }});
}};
""".strip(), encoding="utf-8")

    run_engine_bridge = prepared_provider.run_engine_bridge

    def mock_network(*args, env=None, timeout, **kwargs):
        assert timeout == (1_800 if compose_default else 60)
        return run_engine_bridge(*args, timeout=timeout, env=(env or {}) | {
            "NODE_OPTIONS": f"--import={preload.as_uri()}",
        }, **kwargs)

    def authorize(run_id):
        if keys_recover:
            assert sent.read_text().splitlines() == ["keys", "keys", "refresh"]
        else:
            assert not sent.exists()
        assert not events
        events.append(run_id)

    def record(call):
        assert events == [call.run_id]
        expected = ["keys", "keys", "refresh", "model"] if keys_recover else ["model"]
        if failure == "model_401":
            expected += ["keys", "refresh"]
        assert sent.read_text().splitlines() == expected
        events.append(call)

    def check_response_format():
        wire = json.loads(response_format.read_bytes())
        assert wire["name"] == "IntentProposals"
        assert wire["strict"] is True
        schema = wire["schema"]
        for node in [schema, *schema["$defs"].values()]:
            assert node["additionalProperties"] is False
            assert set(node["required"]) == set(node["properties"])

        def properties(ref):
            return schema["$defs"][ref["$ref"].rsplit("/", 1)[-1]]["properties"]

        variants = [properties(ref) for ref in schema["properties"]["intents"]["items"]["anyOf"]]
        hold = next(variant for variant in variants if variant["action"].get("const") == "HOLD")
        trade = next(variant for variant in variants if "REDUCE" in variant["action"].get("enum", []))
        assert set(trade["action"]["enum"]) == {"ADD", "BUY", "REDUCE", "SELL"}
        for variant in [hold, trade]:
            review = properties(variant["horizon"])["review_after_hours"]
            assert {option["type"] for option in review["anyOf"]} == {"integer", "null"}
            assert variant["notional_usd"]["type"] == "string"
        for field in ["confidence", "expected_return_pct"]:
            assert trade[field]["type"] == "number"
            assert {option["type"] for option in hold[field]["anyOf"]} == {"number", "null"}
        assert trade["evidence_ids"]["minItems"] == 1

    monkeypatch.setattr(prepared_provider, "run_engine_bridge", mock_network)
    attempt_deadline = datetime.now(UTC) + timedelta(minutes=31)
    arguments = dict(
        archive_root=tmp_path, owner_identity_registry=ArchiveReference.model_validate(registry),
        provider_config=prepared_provider.ProviderConfig.model_validate(config),
        authorize_call=authorize, record_call=record,
    )
    if failure and not keys_recover:
        code, status = {
            "model_401": ("provider_auth_rejected", 401),
            "keys_403": ("chatgpt_auth_unavailable", 403),
            "refresh_400": ("chatgpt_refresh_rejected", 400),
            "refresh_network": ("chatgpt_auth_unavailable", None),
            "model_network": ("provider_network_error", None),
            "model_429": ("provider_rate_limit", 429),
            "model_400_schema": ("provider_http_error", 400),
            "model_400_unsupported_parameter": ("provider_http_error", 400),
            "model_400_non_json": ("provider_http_error", 400),
            "model_400_unknown": ("provider_http_error", 400),
            "model_400_oversized": ("provider_http_error", 400),
            "invalid_json": ("provider_invalid_json", None),
            "null_forecast": ("provider_invalid_schema", None),
        }[failure]
        with pytest.raises(ValueError, match=rf"typed portfolio output failed.*{code}") as raised:
            prepared_provider.analyze_prepared_provider(request, 1, attempt_deadline, Event(), **arguments)
        assert credential not in str(raised.value)
        diagnostic = raised.value.__cause__
        assert isinstance(diagnostic, prepared_provider.WorkerDiagnostic)
        assert diagnostic.http_status == status
        assert diagnostic.model_dispatched == (not renew_before_dispatch)
        if failure == "model_400_schema":
            assert diagnostic.provider_error == {
                "code": "invalid_json_schema", "type": "invalid_request_error",
                "parameter": "text.format.schema", "request_id": "req_abcdef0123456789abcdef0123456789",
            }
        elif failure == "model_400_unsupported_parameter":
            assert diagnostic.provider_error == {"code": "unsupported_parameter", "parameter": "temperature"}
        elif failure in {"model_400_unknown", "model_400_non_json"}:
            assert diagnostic.provider_error == {}
        elif failure == "model_400_oversized":
            assert diagnostic.provider_error == {"request_id": "req_abcdef0123456789abcdef0123456789"}
        elif failure == "model_429":
            assert diagnostic.provider_error == {"code": "rate_limit_exceeded"}
        if renew_before_dispatch:
            assert not events
            expected = ["keys"] * 3 if failure == "keys_403" else ["keys", "refresh"]
            assert sent.read_text().splitlines() == expected
            return
        run_id, call = events
        check_response_format()
        assert call.run_id == run_id and call.provider == provider
        if failure in {"invalid_json", "null_forecast"}:
            assert call.status == "completed" and call.output_tokens == 240
            return
        assert call.status == "failed"
        assert call.usage_source == "unavailable"
        return
    result = prepared_provider.analyze_prepared_provider(request, 1, attempt_deadline, Event(), **arguments)
    check_response_format()
    run_id, call = events
    assert call.run_id == run_id and call.provider == provider and call.status == "completed"
    assert call.model == model
    assert (call.input_tokens, call.output_tokens) == (80, 240)
    assert (call.cache_read_tokens, call.reasoning_tokens) == (10, 5)
    result_intent = result["batch"]["intents"][0]
    assert result_intent["action"] == action
    assert result_intent["expected_return_pct"] == proposals["intents"][0]["expected_return_pct"]
    if follow_up is None:
        assert "follow_up" not in result_intent
    else:
        assert result_intent["follow_up"] == follow_up
    if hold_watch is None:
        assert "hold_watch" not in result_intent
    else:
        assert result_intent["hold_watch"] == hold_watch
    if observation_expiry is not None:
        assert datetime.fromisoformat(result["batch"]["expires_at"]) == observation_expiry
    if review_hours is None:
        assert "review_after_hours" not in result_intent["horizon"]
    else:
        assert result_intent["horizon"]["review_after_hours"] == review_hours
