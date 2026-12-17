"""Opt-in paper round trip through scheduled provider research and real Control."""

import json
import os
import re
import subprocess
import time
from concurrent.futures import ThreadPoolExecutor
from datetime import UTC, datetime, timedelta
from secrets import token_hex
from threading import Event
from urllib.parse import parse_qs, urlsplit
from uuid import uuid4

import pytest
from mocks import ExitProvider, MockProvider
from service import (
    ROOT,
    build_go_commands,
    paper_runtime,
    process,
    request,
    wait_for_resource,
)
from test_entry_cycles import AT, bind_tape, identity_fixture, put
from test_provider_worker import CONFIG

from tradingbot import entry_cycles, review_cycles, worker
from tradingbot.adapters import prepared_provider

DATABASE_URL = os.environ.get("TRADINGBOT_PROVIDER_TEST_DATABASE_URL")
ACCOUNTS_DATABASE_URL = os.environ.get("TRADINGBOT_PROVIDER_TEST_ACCOUNTS_DATABASE_URL")
pytestmark = pytest.mark.skipif(
    not DATABASE_URL, reason="set TRADINGBOT_PROVIDER_TEST_DATABASE_URL to a disposable PostgreSQL database"
)


@pytest.fixture
def services(tmp_path):
    if not ACCOUNTS_DATABASE_URL or any(
        urlsplit(dsn).hostname != "127.0.0.1" for dsn in (DATABASE_URL, ACCOUNTS_DATABASE_URL)
    ):
        pytest.fail("provider integration requires opt-in local PostgreSQL DSNs for Jobs and Accounts")
    accounts, trading_api, paper, pin = build_go_commands(
        tmp_path, "accounts", "trading-api", "paper", "paper-quote-pin",
    )
    with paper_runtime(accounts, DATABASE_URL, ACCOUNTS_DATABASE_URL) as (port, env):
        yield port, env, trading_api, paper, pin


def setup_entry(root, account, scheduled):
    _, plan, bundle = identity_fixture(root)
    plan["account_id"] = account

    def shift(value):
        return (scheduled + (datetime.fromisoformat(value) - AT)).isoformat()

    registry_name = plan["identity_registry"]["ref"]
    registry = json.loads((root / registry_name).read_bytes())
    for item in registry["entries"]:
        for field in ("effective_at", "available_at"):
            item[field] = shift(item[field])
    plan["identity_registry"] = put(root, registry_name, registry)

    screening_name = plan["occurrences"][0]["screening"]["ref"]
    screening = json.loads((root / screening_name).read_bytes())
    archive_name = screening["data_manifest"]["ref"]
    archive = json.loads((root / archive_name).read_bytes())
    archive["source_mode"] = "local_archive"
    for row in archive["records"]:
        for field in ("event_time", "available_at", "ingested_at"):
            row[field] = shift(row[field])
        if row["kind"] == "listing":
            row["payload"]["effective_at"] = shift(row["payload"]["effective_at"])
    filing = next(row for row in archive["records"] if row["kind"] == "filing")
    archive["records"].append(filing | {
        "kind": "news", "record_id": "pre-entry-news",
        "payload": {"security_id": "fixture-current", "headline": "Fixture opening catalyst"},
    })
    screening.pop("max_llm_calls")
    screening.update(
        analysis_mode="prepared_provider",
        data_manifest=put(root, archive_name, archive),
    )
    marks = bundle["snapshot_context"]["marks"]
    for mark in marks:
        mark["at"] = mark["available_at"] = (scheduled - timedelta(seconds=5)).isoformat()
        if mark["instrument"]["instrument_id"] == "fixture:TSLA":
            mark["price_usd"] = "100"
    plan["occurrences"] = [{
        "scheduled_at": scheduled.isoformat(), "max_lateness_seconds": 120,
        "marks": put(root, "entry-marks.json", marks),
        "screening": put(root, screening_name, screening),
    }]

    tape_name = plan["quote_tape"]["ref"]
    tape = bind_tape(json.loads((root / tape_name).read_bytes()), account,
                     plan["identity_registry"]["sha256"])
    original = tape["observations"][0]["quote"]
    # The owner pins the simulated tape before either decision. Availability
    # must follow each durable completion, even on a slower test host.
    tape["observations"] = [
        {
            "available_at": (scheduled + timedelta(seconds=seconds, milliseconds=25)).isoformat(),
            "firmness": "firm",
            "quote": original | {
                "observed_at": (scheduled + timedelta(seconds=seconds)).isoformat(),
                "expires_at": (scheduled + timedelta(seconds=seconds + 20)).isoformat(),
                "side": side, "gross_usd": gross, "quantity_raw": "100",
            },
        }
        for seconds in range(1, 151)
        for side, gross in (("BUY", "100"), ("SELL", "115"))
    ]
    plan["quote_tape"] = put(root, tape_name, tape)
    return put(root, "provider-entry.json", plan), plan, archive, marks


def setup_review(root, owner, order_id, cutoff, archive, marks):
    event = {"kind": "news", "provider": "selection-fixture", "record_id": "held-catalyst"}
    captured = cutoff.isoformat()
    records = archive["records"] + [event | {
        "symbol": "TSLA", "revision": 1,
        "event_time": captured, "available_at": captured, "ingested_at": captured,
        "payload": {"security_id": "fixture-current", "headline": "Fixture issuer exit catalyst"},
    }]
    for mark in marks:
        mark["at"] = mark["available_at"] = captured
        if mark["instrument"]["instrument_id"] == "fixture:TSLA":
            mark["price_usd"] = "110"
    return put(root, "provider-review.json", {
        "schema_version": "0.1", "account_id": owner["account_id"], "schedule_id": "catalog-review",
        **{key: owner[key] for key in ("policy", "identity_registry", "quote_tape")},
        "occurrences": [{
            "opening_order_id": order_id, "as_of": captured, "release_at": captured,
            "max_lateness_seconds": 120, "event": event,
            "data_manifest": put(root, "review-market.json", archive | {"records": records}),
            "marks": put(root, "review-marks.json", marks),
        }],
    })


def command(executable, env, *arguments):
    output = subprocess.check_output([executable, *arguments], env=env, timeout=40)
    return [json.loads(row) for row in output.splitlines()]


def expected_notification(order, recorded_at):
    fill, = order["fills"]
    event_id = fill["event_id"]
    return {
        "version": "1.1", "id": f"paper:{order['account_id']}:{event_id}",
        "mode": "paper", "source": "paper_ledger", "currency": "USD",
        **{key: order[key] for key in ("account_id", "order_id", "decision_id", "quote_id", "research_job_id", "side")},
        **order["instrument"],
        **{key: fill[key] for key in ("quantity_raw", "gross_usd", "fee_usd")},
        "fill_event_id": event_id, "filled_at": fill["observed_at"], "recorded_at": recorded_at[event_id],
    }


@pytest.mark.usefixtures("provider_startup_available")
def test_scheduled_provider_buy_and_catalyst_sell_apply_to_real_paper_ledger(tmp_path, monkeypatch, services):
    accounts_database = urlsplit(ACCOUNTS_DATABASE_URL)
    notifications = os.environ.get("TRADINGBOT_TEST_PROVIDER_NOTIFICATIONS") == "1"
    if notifications:
        paths = parse_qs(accounts_database.query).get("search_path", [])
        if accounts_database.port is None or len(paths) != 1 or not re.fullmatch(r"provider_paper_[a-z0-9]+", paths[0]):
            pytest.fail("provider notification integration requires a dedicated loopback provider_paper schema")
    account_id = str(uuid4())
    port, env, trading_api, paper, pin = services
    scheduler_token, worker_token = token_hex(32), token_hex(32)
    research_credentials = {
        "TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN": scheduler_token,
        "TRADINGBOT_RESEARCH_WORKER_TOKEN": worker_token,
    }
    api = [trading_api, "-listen", f"127.0.0.1:{port}", "--allow-unauthenticated-loopback"]
    with process(api, env | research_credentials) as startup:
        wait_for_resource(port, "/readyz", startup)
        status, account = request(
            port, "/v1/paper/accounts", {"account_id": account_id, "initial_cash_usd": "1000"},
        )
        assert status == 201
    # Build the pinned schedule after the account exists even on a slow host.
    scheduled = max(datetime.now(UTC), datetime.fromisoformat(account["created_at"])) + timedelta(seconds=2)
    entry_ref, owner, archive, marks = setup_entry(tmp_path, account_id, scheduled)
    registry, tape = owner["identity_registry"], owner["quote_tape"]
    env["TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256"] = registry["sha256"]
    quote_root = tmp_path / "quotes"
    quote_root.mkdir()
    observed = []
    stop = Event()

    def invoke(*arguments):
        result, = command(paper, env, *arguments)
        return result

    def model(config, *, callbacks, timeout):
        assert config["deep_think_llm"] == CONFIG["deep_think_llm"] and timeout > 0
        model_type = ExitProvider if observed else MockProvider
        return model_type(callbacks=callbacks, observe_request=observed.append)

    def settle(job_id, side, gross, running):
        route = f"/v1/research/jobs/{job_id}"
        assert request(port, route)[0] == 401
        receipt = wait_for_resource(port, route + "/result", running, timeout=30, token=scheduler_token)
        assert receipt["result"]["batch"]["intents"][0]["action"] == side
        end = time.monotonic() + 12
        while time.monotonic() < end:
            published, = command(pin, env, "--account", account_id, "--tape",
                                  str(tmp_path / tape["ref"]), "--sha256", tape["sha256"],
                                  "--quote-root", str(quote_root))
            assert published["job_id"] == job_id
            if published["status"] == "pinned":
                break
            assert published["status"] == "awaiting_quote"
            time.sleep(0.1)
        else:
            pytest.fail("no eligible owner-pinned synthetic quote became visible")
        applied, = command(paper, env, *order_arguments)
        assert (applied["job_id"], applied["status"]) == (job_id, "applied")
        execution = applied["application"]["execution"]
        order = execution["order"]
        assert (order["status"], order["side"], order["quantity_raw"]) == ("filled", side, "100")
        fill, = order["fills"]
        assert (fill["gross_usd"], fill["fee_usd"]) == (gross, "0")
        return order

    route = f"/v1/paper/accounts/{account_id}"
    order_arguments = (
        "orders", "--account", account_id, "--policy", str(tmp_path / owner["policy"]["ref"]),
        "--quote-root", str(quote_root), "--archive-root", str(tmp_path),
        "--identity-quote-tape-sha256", tape["sha256"],
    )
    monkeypatch.setattr(prepared_provider, "_create_model", model)
    with process(api, env | research_credentials) as running:
        wait_for_resource(port, "/readyz", running)
        time.sleep(max(0, (scheduled - datetime.now(UTC)).total_seconds()))
        journal = tmp_path / "entry-journal"
        entry, = entry_cycles.run_cycles(
            tmp_path, entry_ref, journal, invoke, trusted_identity_registry_sha256=registry["sha256"],
        )["occurrences"]
        assert entry["status"] == "queued" and entry["created"]
        with ThreadPoolExecutor(max_workers=1) as executor:
            running_worker = executor.submit(
                worker.run_worker, f"http://127.0.0.1:{port}", "paper-provider-fixture", stop=stop,
                archive_root=tmp_path, identity_registry=registry, provider_config=CONFIG,
                poll_interval=0.05, heartbeat_interval=1, worker_token=worker_token,
            )
            try:
                purchase = settle(entry["job_id"], "BUY", "100", running)
                opened = request(port, route)[1]
                assert (opened["version"], opened["cash_usd"], opened["reserved_cash_usd"]) == (3, "900", "0")
                assert opened["positions"][0]["quantity_raw"] == "100"
                cutoff = datetime.now(UTC)
                review_ref = setup_review(tmp_path, owner, purchase["order_id"], cutoff, archive, marks)
                review, = review_cycles.run_cycles(
                    tmp_path, review_ref, tmp_path / "review-journal", invoke,
                    trusted_identity_registry_sha256=registry["sha256"],
                )["occurrences"]
                assert review["status"] == "queued" and review["created"]
                assert review["job_id"] != entry["job_id"]
                sale = settle(review["job_id"], "SELL", "115", running)
                final = request(port, route)[1]
                assert (final["version"], final["cash_usd"], final["reserved_cash_usd"]) == (5, "1015", "0")
                assert not final["positions"]
                assert not command(paper, env, *order_arguments)
                assert request(port, route)[1] == final

            finally:
                stop.set()
            running_worker.result(timeout=10)
        if notifications:
            status, events = request(port, route + "/events")
            assert status == 200
            recorded_at = {event["event_id"]: event["recorded_at"] for event in events}

    buy, sell = observed
    assert not buy["portfolio"]["positions"]
    assert sell["portfolio"]["positions"][0]["instrument_id"] == "fixture:TSLA"
    assert "Fixture issuer exit catalyst" in sell["reports"]["TSLA"]["news_report"]
    if notifications:
        notification_env = env | {
            "TRADINGBOT_TEST_PROVIDER_NOTIFICATION_DSN": ACCOUNTS_DATABASE_URL,
            "TRADINGBOT_TEST_PROVIDER_NOTIFICATION_FILLS": json.dumps(
                [expected_notification(order, recorded_at) for order in (purchase, sale)]
            ),
        }
        if brokers := os.getenv("TRADINGBOT_TEST_KAFKA_BROKERS"):
            notification_env["TRADINGBOT_TEST_KAFKA_BROKERS"] = brokers
        subprocess.run(
            ["go", "test", "-mod=readonly", "-count=1", "-v",
             "-run", "^TestPreparedProviderPaperNotifications$", "./tests"],
            cwd=ROOT / "services/trading-api", timeout=150, check=True,
            env=notification_env,
        )
