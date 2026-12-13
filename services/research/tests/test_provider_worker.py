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
     ("budget", None, False), ("usage", None, False), ("synthetic", None, False)],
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

    class RussianBriefProvider(MockProvider):
        def _generate(self, messages, stop=None, run_manager=None, **kwargs):
            assert "Write the thesis and invalidation conditions in Russian" in messages[0].content
            assert "first element of thesis" in messages[0].content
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
            }
            lease["claim_id"] = payload["claim_id"]
            lease["attempt"] = claim_count + 1
            return 200, lease | {"request": request}
        assert payload["lease_token"] == lease_token
        if route == "heartbeat":
            return 200, lease
        if route == "authorize-call":
            if denial == "permit":
                return 409, {}
            if denial == "budget":
                return 422, {"error": "budget_exhausted"}
            permit = {"job_id": request["job_id"], "attempt": 1, "call_id": payload["call_id"]}
            return 201, permit
        if route == "record-call":
            assert payload["call_usage_schema_version"] == "0.2"
            call = payload["call"]
            assert call["run_id"] == permit["call_id"]
            assert (call["provider"], call["model"], call["role"], call["status"]) == (
                "chatgpt", "gpt-5.4", "portfolio_allocator", "completed",
            )
            assert (call["input_tokens"], call["output_tokens"]) == (80, 240)
            if denial == "usage":
                return 409, {}
            return 201, permit | {"recorded_at": datetime.now(UTC).isoformat()}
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
        technical, = [row for row in saved_market["records"] if row["provider"] == "yahoo-finance"]
        assert technical["revision"] == 1 and len(technical["payload"]["yahoo_adjusted_closes"]) == 23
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
    ("provider", "failure", "compose_default", "key_file", "portfolio"),
    [
        ("chatgpt", None, True, False, False),
        ("chatgpt", None, False, False, False),
        ("openai", None, False, False, False),
        ("openai", None, False, True, False),
        ("chatgpt", "model_401", False, False, False),
        ("chatgpt", "keys_network_once", False, False, False),
        ("chatgpt", "refresh_400", False, False, False),
        ("chatgpt", "refresh_network", False, False, False),
        ("chatgpt", "model_network", False, False, False),
        ("openai", "model_429", False, False, False),
        ("openai", "invalid_json", False, False, False),
        ("chatgpt", None, True, False, True),
        ("openai", "invalid_json", False, False, True),
    ],
)
def test_native_tradingagents_provider_dispatches_at_most_once(
    tmp_path, monkeypatch, provider, failure, compose_default, key_file, portfolio,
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
    renew_before_dispatch = failure in {"keys_network_once", "refresh_400", "refresh_network"}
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
    proposals = PROPOSALS
    if portfolio:
        proposals = {"intents": [
            intent | {"horizon": intent["horizon"] | {"review_after_hours": 24}}
            for intent in PROPOSALS["intents"]
        ]}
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
import {{ appendFileSync }} from "node:fs";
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
    assert.equal(body.text.format.name, "IntentProposals");
    assert.equal(body.text.format.schema.additionalProperties, false);
    assert.equal(body.text.format.schema.$defs.IntentProposal.properties.notional_usd.type, "string");
    assert.equal(body.input[0].role, "developer");
    assert.equal(body.input[1].role, "user");
    if ({json.dumps(portfolio)}) assert.match(JSON.stringify(body.input[0]), /Choose at most one non-HOLD intent/);
    record("model");
    if (failure === "model_network") throw new TypeError("network reset");
    if (failure === "model_401") return Response.json({{}}, {{ status: 401 }});
    if (failure === "model_429") return Response.json({{
        error: {{ message: {json.dumps(credential)}, code: "rate_limit_exceeded" }},
    }}, {{ status: 429 }});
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
        if failure == "keys_network_once":
            assert sent.read_text().splitlines() == ["keys", "keys", "refresh"]
        else:
            assert not sent.exists()
        assert not events
        events.append(run_id)

    def record(call):
        assert events == [call.run_id]
        assert sent.read_text().splitlines() == {
            "model_401": ["model", "keys", "refresh"],
            "keys_network_once": ["keys", "keys", "refresh", "model"],
        }.get(failure, ["model"])
        events.append(call)

    monkeypatch.setattr(prepared_provider, "run_engine_bridge", mock_network)
    attempt_deadline = datetime.now(UTC) + timedelta(minutes=31)
    arguments = dict(
        archive_root=tmp_path, owner_identity_registry=ArchiveReference.model_validate(registry),
        provider_config=prepared_provider.ProviderConfig.model_validate(config),
        authorize_call=authorize, record_call=record,
    )
    if failure and failure != "keys_network_once":
        code, status = {
            "model_401": ("provider_auth_rejected", 401),
            "refresh_400": ("chatgpt_refresh_rejected", 400),
            "refresh_network": ("chatgpt_auth_unavailable", None),
            "model_network": ("provider_network_error", None),
            "model_429": ("provider_rate_limit", 429),
            "invalid_json": ("provider_invalid_json", None),
        }[failure]
        with pytest.raises(ValueError, match=rf"typed portfolio output failed.*{code}") as raised:
            prepared_provider.analyze_prepared_provider(request, 1, attempt_deadline, Event(), **arguments)
        assert credential not in str(raised.value)
        diagnostic = raised.value.__cause__
        assert isinstance(diagnostic, prepared_provider.WorkerDiagnostic)
        assert diagnostic.http_status == status
        assert diagnostic.model_dispatched == (not renew_before_dispatch)
        if renew_before_dispatch:
            assert not events
            assert sent.read_text().splitlines() == ["keys", "refresh"]
            return
        run_id, call = events
        assert call.run_id == run_id and call.provider == provider
        if failure == "invalid_json":
            assert call.status == "completed" and call.output_tokens == 240
            return
        assert call.status == "failed"
        assert call.usage_source == "unavailable"
        return
    result = prepared_provider.analyze_prepared_provider(request, 1, attempt_deadline, Event(), **arguments)
    run_id, call = events
    assert call.run_id == run_id and call.provider == provider and call.status == "completed"
    assert call.model == model
    assert (call.input_tokens, call.output_tokens) == (80, 240)
    assert (call.cache_read_tokens, call.reasoning_tokens) == (10, 5)
    assert result["batch"]["intents"][0]["action"] == "BUY"
