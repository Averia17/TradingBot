import hashlib
import json
from datetime import UTC, datetime, timedelta
from pathlib import Path
from threading import Event
from uuid import uuid4

import pytest
from mocks import PROPOSALS, MockProvider

from tradingbot import worker
from tradingbot.adapters import prepared_provider
from tradingbot.selection import plan_research
from tradingbot.snapshots import ArchiveReference

CONFIG = {"llm_provider": "chatgpt", "deep_think_llm": "gpt-5.4"}
EXAMPLES = Path(__file__).resolve().parents[1] / "examples" / "selection"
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
    return job | {
        "job_schema_version": "0.3", "analysis_mode": "prepared_provider", "max_llm_calls": 1,
    }, registry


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
    ("denial", "strategy_profile"),
    [(None, None), (None, "swing_3d_v1"), (None, "swing_3d_early_entry_v1"),
     ("permit", None), ("usage", None), ("synthetic", None)],
)
def test_opt_in_worker_publishes_real_model_boundary_only_after_durable_permit_and_usage(
    tmp_path, monkeypatch, control_server, denial, strategy_profile,
):
    request, registry = prepared_job(
        tmp_path, "synthetic_fixture" if denial == "synthetic" else "local_archive"
    )
    if strategy_profile is not None:
        request["strategy_profile"] = strategy_profile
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
        if route == "claim" and events:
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
            return 200, lease | {"request": request}
        assert payload["lease_token"] == lease_token
        if route == "heartbeat":
            return 200, lease
        if route == "authorize-call":
            if denial == "permit":
                return 409, {}
            permit = {"job_id": request["job_id"], "attempt": 1, "call_id": payload["call_id"]}
            return 201, permit | {"remaining_llm_calls": 0}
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
    with control_server(respond) as (origin, _):
        worker.run_worker(
            origin, "provider-test", stop=stop, archive_root=tmp_path,
            identity_registry=registry, provider_config=CONFIG, poll_interval=0.001,
        )
    expected = ["claim", "heartbeat"]
    if denial != "synthetic":
        expected.append("authorize-call")
    if denial in {None, "usage"}:
        expected += ["model", "record-call"]
    if denial is None:
        expected.append("complete")
    assert events == expected
    if denial is not None:
        assert not results
        return

    result, = results
    assert result["result_schema_version"] == "0.4"
    assert result["batch"]["intents"][0]["action"] == "BUY"
    assert datetime.fromisoformat(result["batch"]["expires_at"]) <= deadline
    assert set(result["reports"]["TSLA"]) == {"market_report", "fundamentals_report", "news_report"}
    metadata = result["metadata"]
    assert metadata["source_mode"] == "prepared_archive_research"
    assert (metadata["llm_calls"], metadata["missing_usage_calls"], metadata["usd_cost"]) == (1, 0, None)
    proof = metadata["provenance"]
    assert proof["archive_source_mode"] == "local_archive"
    assert proof["model_provider"] == "chatgpt"
    assert proof["model_id"] == "gpt-5.4"
    assert proof["security_bindings"] == request["security_bindings"]


@pytest.mark.parametrize(
    ("provider", "rejected", "compose_default", "key_file"),
    [
        ("chatgpt", False, True, False),
        ("chatgpt", False, False, False),
        ("openai", False, False, False),
        ("openai", False, False, True),
        ("chatgpt", True, False, False),
    ],
)
def test_native_tradingagents_provider_dispatches_at_most_once(
    tmp_path, monkeypatch, provider, rejected, compose_default, key_file,
):
    request, registry = prepared_job(tmp_path, "local_archive")
    if compose_default:
        path = Path(__file__).resolve().parents[3] / "deploy" / "research" / "provider-config.json"
        config = worker.load_provider_config(path)
    else:
        config = CONFIG | {"llm_provider": provider}
    model = "gpt-6.2-astra" if compose_default else "gpt-5.4"
    effort = "max" if compose_default else "medium"
    events = []
    credential = "synthetic-test-provider-token"
    auth_file = tmp_path / "chatgpt-auth.json"
    auth_file.write_text(
        json.dumps({
            "account": {"client_id": "test-client", "subject": "test-subject"},
            "tokens": {
                "access_token": credential,
                "refresh_token": "fixture-refresh-token",
                "expires_at": datetime.now(UTC).timestamp() + 3600,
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
    sse = "".join(f"data: {json.dumps(event)}\n\n" for event in [
        {"type": "response.output_item.added", "output_index": 0,
         "item": {"id": "msg_fixture", "type": "message"}},
        {"type": "response.output_text.delta", "item_id": "msg_fixture",
         "output_index": 0, "delta": json.dumps(PROPOSALS)},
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
const rejected = {json.dumps(rejected)};
const record = (operation) => appendFileSync({json.dumps(str(sent))}, operation + "\\n");
globalThis.fetch = async (input, init) => {{
    if (rejected && String(input) === "https://auth.openai.com/.well-known/jwks.json") {{
        record("keys");
        return Response.json({{ keys: [{{ kty: "RSA", kid: "fixture", n: "AQ", e: "AQAB" }}] }});
    }}
    if (rejected && String(input) === "https://auth.openai.com/api/accounts/oauth/token") {{
        record("refresh");
        assert.equal(init.body.get("grant_type"), "refresh_token");
        return Response.json({{ access_token: "fixture-renewed-access", expires_in: 3600 }});
    }}
    assert.equal(String(input), "https://api.openai.com/v1/responses");
    assert.equal(init.method, "POST");
    assert.equal(new Headers(init.headers).get("authorization"), {json.dumps(f'Bearer {credential}')});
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
    record("model");
    if (rejected) return Response.json({{}}, {{ status: 401 }});
    return new Response({json.dumps(sse)}, {{ headers: {{ "Content-Type": "text/event-stream" }} }});
}};
""".strip(), encoding="utf-8")

    run_engine_bridge = prepared_provider.run_engine_bridge

    def mock_network(*args, env=None, timeout, **kwargs):
        assert timeout == (600 if compose_default else 60)
        return run_engine_bridge(*args, timeout=timeout, env=(env or {}) | {
            "NODE_OPTIONS": f"--import={preload.as_uri()}",
        }, **kwargs)

    def authorize(run_id):
        assert not sent.exists() and not events
        events.append(run_id)

    def record(call):
        assert events == [call.run_id]
        assert sent.read_text().splitlines() == (
            ["model", "keys", "refresh"] if rejected else ["model"]
        )
        events.append(call)

    monkeypatch.setattr(prepared_provider, "run_engine_bridge", mock_network)
    attempt_deadline = datetime.now(UTC) + timedelta(minutes=15)
    arguments = dict(
        archive_root=tmp_path, owner_identity_registry=ArchiveReference.model_validate(registry),
        provider_config=prepared_provider.ProviderConfig.model_validate(config),
        authorize_call=authorize, record_call=record,
    )
    if rejected:
        with pytest.raises(ValueError, match="typed portfolio output failed"):
            prepared_provider.analyze_prepared_provider(request, 1, attempt_deadline, Event(), **arguments)
        run_id, call = events
        assert call.run_id == run_id and call.provider == provider and call.status == "failed"
        assert call.usage_source == "unavailable"
        return
    result = prepared_provider.analyze_prepared_provider(request, 1, attempt_deadline, Event(), **arguments)
    run_id, call = events
    assert call.run_id == run_id and call.provider == provider and call.status == "completed"
    assert call.model == model
    assert (call.input_tokens, call.output_tokens) == (80, 240)
    assert (call.cache_read_tokens, call.reasoning_tokens) == (10, 5)
    assert result["batch"]["intents"][0]["action"] == "BUY"
