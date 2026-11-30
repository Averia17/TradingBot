"""Verify the isolated Compose project and print its local image manifest."""

import argparse
import hashlib
import json
import os
import socket
import subprocess
import tempfile
import time
from datetime import UTC, datetime, timedelta
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.request import ProxyHandler, Request, build_opener
from uuid import uuid4

ROOT = Path(__file__).resolve().parents[2]
HTTP = build_opener(ProxyHandler({}))
JOBS = "/v1/research/jobs"


def checked(condition, message):
    if not condition:
        raise RuntimeError(message)


def request(origin, path, expected, body=None, *, timeout=3):
    payload = json.dumps(body).encode() if body is not None else None
    req = Request(origin + path, payload, {"Content-Type": "application/json"})
    try:
        with HTTP.open(req, timeout=timeout) as response:
            status, raw = response.status, response.read()
    except HTTPError as exc:
        with exc:
            status, raw = exc.code, exc.read()
    statuses = expected if isinstance(expected, tuple) else (expected,)
    checked(status in statuses, f"{path} returned HTTP {status}, expected {expected}")
    return json.loads(raw) if raw else None


def enqueue(origin, label, archive_root=None):
    portfolio = json.loads((ROOT / "contracts/valid-portfolio.json").read_text(encoding="utf-8"))
    portfolio.update(
        snapshot_id=str(uuid4()), as_of=(datetime.now(UTC) - timedelta(seconds=5)).isoformat()
    )
    manifest = {"ref": f"offline/smoke/{label}", "sha256": "a" * 64}
    if archive_root is not None:
        observed = portfolio["as_of"]
        archive = {
            "schema_version": "0.1",
            "source_mode": "synthetic_fixture",
            "records": [
                {
                    "kind": "bar",
                    "provider": "compose-paper",
                    "record_id": "pinned-mark",
                    "symbol": "TSLA",
                    "revision": 1,
                    "event_time": observed,
                    "available_at": observed,
                    "ingested_at": observed,
                    "payload": {"close": "102.12345678"},
                }
            ],
        }
        raw = json.dumps(archive).encode()
        path = archive_root / "paper-smoke.json"
        path.write_bytes(raw)
        path.chmod(0o644)
        manifest = {"ref": path.name, "sha256": hashlib.sha256(raw).hexdigest()}
    job = {
        "job_schema_version": "0.1",
        "job_id": str(uuid4()),
        "portfolio": portfolio,
        "requested_symbols": ["TSLA"],
        "max_llm_calls": 20,
        "data_manifest": manifest,
        "policy_version": "packaging-smoke-v1",
    }
    request(origin, JOBS, 201, job)
    return job


def completed_result(origin, job, *, result_version="0.2"):
    path = f"{JOBS}/{job['job_id']}/result"
    deadline = time.monotonic() + 45
    while time.monotonic() < deadline:
        try:
            with HTTP.open(origin + path, timeout=3) as response:
                receipt = json.load(response)
                break
        except HTTPError as exc:
            exc.close()
            if exc.code != 404:
                raise
        except (TimeoutError, URLError):
            pass
        time.sleep(0.25)
    else:
        raise RuntimeError(f"timed out waiting for research job {job['job_id']}")
    result = receipt["result"]
    checked(result["result_schema_version"] == result_version, "unexpected result version")
    checked(
        result["batch"]["portfolio_snapshot_id"] == job["portfolio"]["snapshot_id"],
        "snapshot mismatch",
    )
    checked(
        result["metadata"]["source_mode"] == "tradingagents_offline", "unexpected execution source"
    )
    checked(0 < result["metadata"]["llm_calls"] <= job["max_llm_calls"], "invalid model call count")
    checked(result["metadata"]["usd_cost"] is None, "unexpected billing evidence")
    return receipt


def check_research_replay(compose, root, job, receipt):
    exported = compose(
        "exec", "-T", "trading-api", "research-replay-export", "--job", job["job_id"], capture=True
    ).encode("utf-8")
    as_of = datetime.fromisoformat(job["portfolio"]["as_of"])
    completed = datetime.fromisoformat(receipt["completed_at"])
    tape = {
        "schema_version": "0.1",
        "source_mode": "synthetic_fixture",
        "starting_cash_usd": job["portfolio"]["cash_usd"],
        "commission_bps": 10,
        "quotes": [
            {
                "symbol": "TSLA",
                "observed_at": timestamp.isoformat(),
                "available_at": timestamp.isoformat(),
                "bid_usd": "102.10",
                "ask_usd": "102.12",
                "bid_size": 100,
                "ask_size": 100,
            }
            for timestamp in (as_of - timedelta(seconds=1), completed + timedelta(seconds=1))
        ],
        "orders": [],
    }
    tape_raw = json.dumps(tape).encode()
    for name, data in (("export.json", exported), ("tape.json", tape_raw)):
        path = root / name
        path.write_bytes(data)
        path.chmod(0o644)
    report = json.loads(
        compose(
            "--profile",
            "evaluation",
            "run",
            "--rm",
            "--pull",
            "never",
            "--volume",
            f"{root}:/study:ro",
            "evaluation",
            "research-replay",
            "/study/export.json",
            "/study/tape.json",
            "--export-sha256",
            hashlib.sha256(exported).hexdigest(),
            "--tape-sha256",
            hashlib.sha256(tape_raw).hexdigest(),
            "--require-snapshot-continuity",
            capture=True,
        )
    )
    checked(report["alpha_measured"] is False, "synthetic replay claimed measured alpha")
    checked(not report["fills"], "offline HOLD produced an execution")
    checked(
        report["intent_pipeline_connected"]
        and report["snapshot_continuity_verified"] is True
        and [entry["job_id"] for entry in report["research_jobs"]] == [job["job_id"]]
        and [(entry["decision_id"], entry["status"]) for entry in report["decisions"]]
        == [(entry["decision_id"], "hold") for entry in receipt["result"]["batch"]["intents"]],
        "durable research job and decisions did not reach the evaluation report",
    )


def check_research_call_usage(compose, root, job, receipt):
    exported = compose(
        "exec", "-T", "trading-api", "research-usage-export", "--job", job["job_id"], capture=True
    ).encode("utf-8")
    permits = json.loads(exported)
    expected = receipt["result"]["metadata"]["llm_calls"]
    checked(
        permits["job_id"] == job["job_id"]
        and permits["job_status"] == "completed"
        and permits["permit_history_known"]
        and not permits["legacy_budget_unknown"]
        and len(permits["permits"]) == expected
        and all(
            row["callback_payload"] and row["attempt"] == receipt["attempt"]
            for row in permits["permits"]
        ),
        "packaged worker did not preserve all admitted call observations",
    )
    rates = (ROOT / "services/evaluation/examples/research-rate-schedule.json").read_bytes()
    for name, raw in (("permits.json", exported), ("rates.json", rates)):
        path = root / name
        path.write_bytes(raw)
        path.chmod(0o644)
    valuation = json.loads(
        compose(
            "--profile", "evaluation", "run", "--rm", "--pull", "never",
            "--volume", f"{root}:/study:ro", "evaluation", "research-costs",
            "--rates", "/study/rates.json", hashlib.sha256(rates).hexdigest(),
            "--permit-archive", "/study/permits.json", hashlib.sha256(exported).hexdigest(),
            capture=True,
        )
    )
    observed = valuation["archives"][0]
    checked(
        observed["capture_status"] == "complete"
        and observed["permit_provenance"]["permits_without_callback"] == 0
        and observed["permit_provenance"]["permit_count"] == expected
        and valuation["estimated_cost_usd"] is None
        and valuation["actual_billed_cost_usd"] is None,
        "evaluation inferred a cost or lost metered calls",
    )
    return expected


def reject_incompatible_result(origin):
    job = enqueue(origin, "incompatible")
    lease = request(
        origin, JOBS + "/claim", 200, {"worker_id": "incompatible", "claim_id": str(uuid4())}
    )
    checked(lease["job_id"] == job["job_id"], "wrong job claimed")
    fixture = json.loads(
        (ROOT / "contracts/valid-offline-result-request.json").read_text(encoding="utf-8")
    )
    fixture.update(
        worker_id="incompatible", lease_token=lease["lease_token"], result_schema_version="99.0"
    )
    job_path = f"{JOBS}/{job['job_id']}"
    request(origin, job_path + "/complete", 422, fixture)
    request(origin, job_path + "/result", 404)


def check_paper_order(origin):
    account_id = str(uuid4())
    account_path = "/v1/paper/accounts/" + account_id
    account = request(
        origin, "/v1/paper/accounts", 201, {"account_id": account_id, "initial_cash_usd": "1000"}
    )
    reservation = {
        "account_id": account_id,
        "order_id": str(uuid4()),
        "decision_id": str(uuid4()),
        "quote_id": str(uuid4()),
        "snapshot_version": account["version"],
        "instrument": {
            "instrument_id": "fixture:TSLAx",
            "registry_version": "fixture-v1",
            "decimals": 2,
        },
        "side": "BUY",
        "quantity_raw": "125",
        "gross_usd": "20.42",
        "max_fee_usd": "0.58",
        "expires_at": (datetime.now(UTC) + timedelta(minutes=2)).isoformat(),
    }
    order = request(origin, account_path + "/orders", 201, reservation)
    resolve_path = account_path + "/orders/" + reservation["order_id"] + "/resolve"
    event = {
        "account_id": account_id,
        "order_id": reservation["order_id"],
        "event_id": str(uuid4()),
    }
    request(origin, resolve_path, 200, event | {"outcome": "unknown"})
    checked(
        request(origin, account_path, 200)["reserved_cash_usd"] == "21", "unknown lost its reserve"
    )
    fill = event | {
        "event_id": str(uuid4()),
        "outcome": "filled",
        "gross_usd": "20.42",
        "fee_usd": "0.08",
        "observed_at": (
            datetime.fromisoformat(order["created_at"]) + timedelta(microseconds=1)
        ).isoformat(),
    }
    settled = request(origin, resolve_path, 200, fill)
    checked(request(origin, resolve_path, 200, fill) == settled, "paper replay changed the result")
    account = request(origin, account_path, 200)
    checked(account["cash_usd"] == "979.5", "imprecise paper cash")
    checked(account["reserved_cash_usd"] == "0", "resolved order retained reserve")
    checked(account["positions"][0]["quantity_raw"] == "125", "wrong paper position")
    return account_path, account


def write_paper_entry_plan(root, account_id, first):
    def put(name, value):
        path = root / name
        raw = json.dumps(value).encode()
        path.write_bytes(raw)
        path.chmod(0o644)
        return {"ref": name, "sha256": hashlib.sha256(raw).hexdigest()}

    entry = json.loads((ROOT / "contracts/valid-paper-entry-schedule.json").read_bytes())
    context = entry["snapshot_context"]
    original = datetime.fromisoformat(entry["scheduled_at"])
    selection_root = ROOT / "services/research/examples/selection"
    selection = json.loads((selection_root / "request.json").read_bytes())
    for field in ("job_id", "policy_version", "portfolio"):
        del selection[field]
    occurrences = []
    for number, at in enumerate((first, first + timedelta(seconds=20)), 1):
        market = json.loads((selection_root / "market.json").read_bytes())
        for record in market["records"]:
            for field in ("event_time", "available_at", "ingested_at"):
                recorded = datetime.fromisoformat(record[field])
                record[field] = (at - (original - recorded)).isoformat()
        manifest = put(f"entry-market-{number}.json", market)
        observed = (at - timedelta(seconds=5)).isoformat()
        marks = [
            mark | {"at": observed, "available_at": observed} for mark in context["marks"]
        ]
        occurrences.append(
            {
                "scheduled_at": at.isoformat(),
                "max_lateness_seconds": 60,
                "marks": put(f"entry-marks-{number}.json", marks),
                "screening": put(
                    f"entry-screening-{number}.json", selection | {"data_manifest": manifest}
                ),
            }
        )
    tape = json.loads((ROOT / "contracts/valid-paper-quote-tape.json").read_bytes())
    del tape["scope"], tape["job_id"]
    tape.update(paper_quote_tape_schema_version="0.2", account_id=account_id)
    for observation in tape["observations"]:
        observation["available_at"] = observation["quote"]["observed_at"] = first.isoformat()
        observation["quote"]["expires_at"] = (first + timedelta(seconds=30)).isoformat()
    return (
        put(
            "entry-plan.json",
            {
                "schema_version": "0.1",
                "account_id": account_id,
                "schedule_id": entry["schedule_id"],
                "policy": put("policy.json", context["policy"]),
                "occurrences": occurrences,
            },
        ),
        put("quote-tape.json", tape),
    )


def check_paper_relay(compose, account_id, *, build):
    profile = ("--profile", "paper-notifications")
    compose(*profile, "up", "-d", "--build" if build else "--no-build", "trade-events-paper-fill-relay")
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        offset = compose(
            *profile, "exec", "-T", "kafka", "kafka-get-offsets",
            "--bootstrap-server", "kafka:9092", "--topic", "tradingbot.trade.filled.paper.v1",
            capture=True,
        ).strip()
        status = compose(
            *profile, "exec", "-T", "accounts-postgres", "psql", "-U", "accounts", "-d", "accounts", "-Atc",
            f"SELECT count(*) FROM paper_fill_outbox WHERE account_id='{account_id}' AND queued_at IS NOT NULL",
            capture=True,
        ).strip()
        if offset == "tradingbot.trade.filled.paper.v1:0:1" and status == "1":
            break
        time.sleep(0.5)
    else:
        raise RuntimeError("paper fill was not handed off through Accounts HTTP to Kafka")
    checked(
        compose(
            *profile, "exec", "-T", "trade-events-postgres", "psql", "-U", "trade_events",
            "-d", "trade_events", "-Atc",
            "SELECT count(*)=1 AND to_regclass('paper_accounts') IS NULL AND to_regclass('research_jobs') IS NULL FROM pgqueue_tasks",
            capture=True,
        ).strip() == "t",
        "Trade Events database did not contain exactly one locally queued task",
    )


def write_identity_entry_plan(root, account_id, first, registry):
    def put(name, value):
        raw = json.dumps(value).encode()
        path = root / name
        path.write_bytes(raw)
        path.chmod(0o644)
        return {"ref": name, "sha256": hashlib.sha256(raw).hexdigest()}

    entry_root = ROOT / "services/research/examples/entry-cycles"
    selection_root = ROOT / "services/research/examples/selection"
    sample_job = json.loads((selection_root / "identity-request.json").read_bytes())
    sample_at = datetime.fromisoformat(sample_job["portfolio"]["as_of"])
    screening = json.loads((entry_root / "identity-screening.json").read_bytes())
    marks = json.loads((entry_root / "marks.json").read_bytes())
    occurrences = []
    for number, at in enumerate((first, first + timedelta(seconds=20)), 1):
        market = json.loads((selection_root / "identity-market.json").read_bytes())
        for record in market["records"]:
            for field in ("event_time", "available_at", "ingested_at"):
                recorded = datetime.fromisoformat(record[field])
                record[field] = (recorded + (at - sample_at)).isoformat()
            if record["kind"] == "listing":
                record["payload"]["effective_at"] = record["event_time"]
        manifest = put(f"entry-market-{number}.json", market)
        observed = (at - timedelta(seconds=5)).isoformat()
        occurrences.append(
            {
                "scheduled_at": at.isoformat(),
                "max_lateness_seconds": 60,
                "marks": put(
                    f"entry-marks-{number}.json",
                    [mark | {"at": observed, "available_at": observed} for mark in marks],
                ),
                "screening": put(
                    f"entry-screening-{number}.json", screening | {"data_manifest": manifest}
                ),
            }
        )
    tape = json.loads((entry_root / "identity-tape.json").read_bytes())
    tape.update(account_id=account_id, identity_registry_sha256=registry["sha256"])
    (observation,) = tape["observations"]
    quote_at = first + timedelta(seconds=25)
    observation["available_at"] = (quote_at + timedelta(milliseconds=1)).isoformat()
    observation["quote"].update(
        identity_registry_sha256=registry["sha256"],
        observed_at=quote_at.isoformat(),
        expires_at=(quote_at + timedelta(seconds=30)).isoformat(),
    )
    tape_pin = put("identity-tape.json", tape)
    plan = json.loads((ROOT / "contracts/valid-paper-identity-entry-cycle-plan.json").read_bytes())
    policy = json.loads((ROOT / "contracts/valid-paper-policy.json").read_bytes())
    plan.update(
        account_id=account_id,
        identity_registry=registry,
        quote_tape=tape_pin,
        policy=put("policy.json", policy),
        occurrences=occurrences,
    )
    return put("entry-plan.json", plan), tape_pin


def check_scheduled_paper(compose, origin, root, env, registry):
    def sql(query):
        return compose(
            "exec", "-T", "postgres", "psql", "-U", "research_control", "-d", "tradingbot",
            "-v", "ON_ERROR_STOP=1", "-tAc", query, capture=True,
        ).strip()

    def await_dispatch(ready):
        deadline = time.monotonic() + 80
        rows = []
        while time.monotonic() < deadline:
            rows = json.loads(sql(f"""
                SELECT coalesce(json_agg(json_build_object(
                    'job_id', d.job_id, 'status', d.finished_status
                ) ORDER BY j.created_at, d.job_id), '[]')
                FROM research_paper_dispatch d JOIN research_jobs j ON j.id = d.job_id
                WHERE d.account_id = '{account_id}'
                """))
            if ready(rows):
                return rows
            time.sleep(0.5)
        raise RuntimeError(f"timed out waiting for scheduled paper dispatch: {rows}")

    account_id = str(uuid4())
    account_path = "/v1/paper/accounts/" + account_id
    account = request(
        origin, "/v1/paper/accounts", 201, {"account_id": account_id, "initial_cash_usd": "1000"}
    )
    # Use the same clock as durable job admission.
    first = datetime.fromisoformat(sql("SELECT clock_timestamp()::text")) + timedelta(seconds=12)
    plan, tape = write_identity_entry_plan(root, account_id, first, registry)
    env.update(
        TRADINGBOT_PAPER_ACCOUNT_ID=account_id,
        TRADINGBOT_PAPER_CONFIG_DIR=str(root),
        TRADINGBOT_PAPER_ENTRY_PLAN_REF=plan["ref"],
        TRADINGBOT_PAPER_ENTRY_PLAN_SHA256=plan["sha256"],
        TRADINGBOT_PAPER_QUOTE_TAPE_SHA256=tape["sha256"],
    )
    compose("--profile", "paper", "up", "-d", "--no-build", "--pull", "never")
    initial = await_dispatch(lambda rows: bool(rows))
    checked(len(initial) == 1, "did not observe first admission before the second window")
    compose(
        "--profile", "paper", "up", "-d", "--no-build", "--no-deps", "--force-recreate",
        "research-paper-entry",
    )
    finished = await_dispatch(lambda rows: len(rows) == 2 and all(row["status"] for row in rows))
    checked(finished[0]["job_id"] == initial[0]["job_id"], "entry restart changed the first job")
    for number, row in enumerate(finished, 1):
        job = request(origin, f"{JOBS}/{row['job_id']}", 200)["request"]
        receipt = completed_result(origin, job, result_version="0.3")
        checked(
            row["status"] == "hold"
            and receipt["result"]["metadata"]["provenance"]["data_manifest"]["ref"]
            == f"entry-market-{number}.json"
            and receipt["result"]["metadata"]["provenance"]["identity_registry"] == registry,
            "scheduled paper result did not acknowledge HOLD from the pinned archive",
        )
    checked(request(origin, account_path, 200) == account, "scheduled HOLD changed paper balances")
    return finished


def free_port():
    with socket.socket(socket.AF_INET, socket.SOCK_STREAM) as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def docker(*args, env=None, capture=False, **kwargs):
    return subprocess.run(
        ["docker", *args],
        cwd=ROOT,
        env=env,
        check=True,
        text=True,
        stdout=subprocess.PIPE if capture else None,
        **kwargs,
    ).stdout


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--skip-build", action="store_true", help="use the configured local image tags"
    )
    args = parser.parse_args()
    project = f"tradingbot-smoke-{uuid4().hex[:10]}"
    selection_root = ROOT / "services/research/examples/selection"
    registry_path = selection_root / "identity-registry.json"
    registry_data = json.loads(registry_path.read_bytes())
    for entry in registry_data["entries"]:
        entry.update(available_at="2000-01-01T00:00:00Z", effective_at="2000-01-01T00:00:00Z")
    registry_raw = json.dumps(registry_data).encode()
    registry = {"ref": registry_path.name, "sha256": hashlib.sha256(registry_raw).hexdigest()}
    env = os.environ | {
        "COMPOSE_PROFILES": "",
        "TRADINGBOT_CONTROL_PORT": str(free_port()),
        "TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF": registry["ref"],
        "TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256": registry["sha256"],
    }
    images = {
        name: env.setdefault(
            variable,
            f"tradingbot-{name}:local" if args.skip_build else f"tradingbot-{name}:{project}",
        )
        for name, variable in (
            ("trading-api", "TRADINGBOT_CONTROL_IMAGE"),
            ("research", "TRADINGBOT_RESEARCH_IMAGE"),
            ("evaluation", "TRADINGBOT_EVALUATION_IMAGE"),
            ("paper-entry", "TRADINGBOT_PAPER_ENTRY_IMAGE"),
            ("trade-events", "TRADINGBOT_TRADE_EVENTS_IMAGE"),
        )
    }
    original = images["research"]
    candidate = f"tradingbot-research:{project}-candidate"
    origin = "http://127.0.0.1:" + env["TRADINGBOT_CONTROL_PORT"]

    def compose(*args, **kwargs):
        return docker(
            "compose", "-p", project, "-f", "deploy/research/compose.yaml", *args, env=env, **kwargs
        )

    def image_id(tag):
        return docker("image", "inspect", "--format", "{{.Id}}", tag, capture=True).strip()

    try:
        workers = {
            "research-offline": "research-worker-offline",
            "paper": "research-worker-identity",
            "paper-legacy": "research-worker-archive",
            "research-identity": "research-worker-identity",
            "research-provider": "research-worker-provider",
        }
        canonical_paper = {
            "research-worker-identity", "research-paper-entry", "trading-api-paper-orders-identity",
        }
        legacy_paper = {
            "research-worker-archive", "research-paper-entry", "trading-api-paper-orders",
            "trading-api-paper-quote-pin", "trading-api-paper-review",
        }
        paper_processes = canonical_paper | legacy_paper | {"research-paper-review"}
        paper_profiles = {"paper": canonical_paper, "paper-legacy": legacy_paper}
        for profile, worker in workers.items():
            services = set(compose("--profile", profile, "config", "--services", capture=True).splitlines())
            checked(
                services.intersection(workers.values()) == {worker},
                f"{profile} enables unexpected research workers",
            )
            if profile in paper_profiles:
                checked(
                    services.intersection(paper_processes) == paper_profiles[profile],
                    f"{profile} enables unexpected paper processes",
                )
        if not args.skip_build:
            compose("--profile", "research-offline", "--profile", "evaluation", "--profile", "paper", "build")
        compose(
            "--profile", "paper", "--profile", "paper-legacy", "--profile", "paper-review-cycles",
            "config", "--quiet",
        )
        for binary, arguments in (
            ("paper", ("orders", "--help")),
            ("paper", ("schedule-entry", "--help")),
            ("paper", ("schedule-review", "--help")),
            ("paper-check", ("--help",)),
            ("paper-memory", ("record-lesson", "--help")),
            ("paper-memory", ("correct-lesson", "--help")),
            ("paper-memory", ("lessons", "--help")),
            ("paper-nav", ("--help",)),
            ("paper-quote-pin", ("--help",)),
            ("paper-quote-study", ("--help",)),
            ("paper-thesis-outcome", ("--help",)),
            ("paper-shadow-outcome", ("--help",)),
            ("research-replay-export", ("--help",)),
            ("research-schedule-coverage", ("--help",)),
            ("research-usage-export", ("--help",)),
            ("research-budget", ("--help",)),
        ):
            docker(
                "run",
                "--rm",
                "--network",
                "none",
                "--entrypoint",
                f"/usr/local/bin/{binary}",
                images["trading-api"],
                *arguments,
            )
        review_plan_schema = ROOT / "contracts/paper-review-cycle-plan.schema.json"
        packaged_review_schema = json.loads(docker(
            "run", "--rm", "--network", "none", "--entrypoint", "python", images["paper-entry"],
            "-m", "tradingbot.review_cycles", "--schema", capture=True,
        ))
        checked(
            packaged_review_schema == json.loads(review_plan_schema.read_text(encoding="utf-8")),
            "packaged review cycle schema differs from the published contract",
        )
        compose(
            "up", "-d", "--wait", "--wait-timeout", "60", "--no-build",
            "postgres", "trading-api-accounts", "trading-api",
        )
        capabilities = request(origin, "/v1/capabilities", 200)
        checked(capabilities["research_job_call_budget"], "missing durable budget capability")
        checked(capabilities["research_call_usage"], "missing durable model usage capability")
        checked(
            capabilities["paper_orders"] and not capabilities["execution"],
            "unexpected execution capabilities",
        )
        paper_path, paper_account = check_paper_order(origin)
        def owner_schema(container, user, database, own_table, foreign_table):
            return compose(
                "exec", "-T", container, "psql", "-U", user, "-d", database, "-Atc",
                f"SELECT to_regclass('{own_table}') IS NOT NULL AND to_regclass('{foreign_table}') IS NULL",
                capture=True,
            ).strip() == "t"

        checked(
            owner_schema("postgres", "research_control", "tradingbot", "research_jobs", "paper_accounts"),
            "research database contains foreign account tables or lacks its own schema",
        )
        checked(
            owner_schema("accounts-postgres", "accounts", "accounts", "paper_accounts", "research_jobs"),
            "accounts database contains foreign research tables or lacks its own schema",
        )
        compose("stop", "accounts-postgres")
        try:
            request(origin, "/readyz", 200)
            request(origin, paper_path, 503, timeout=8)
            reject_incompatible_result(origin)
        finally:
            compose("up", "-d", "--wait", "--wait-timeout", "60", "--no-build", "trading-api-accounts")
        checked(request(origin, paper_path, 200) == paper_account, "accounts state changed after restarting its database")
        paper_health = json.loads(
            compose(
                "exec", "-T", "trading-api", "paper-check", "--account",
                paper_account["account_id"], "--pipeline", capture=True,
            )
        )
        checked(
            paper_health["status"] == "ok"
            and paper_health["pipeline"]["fill_relay"]["pending_fills"] == 1,
            "paper pipeline check did not report its pending fill",
        )
        check_paper_relay(compose, paper_account["account_id"], build=not args.skip_build)
        daily_budget = json.loads(
            compose("exec", "-T", "trading-api", "research-budget", "show", capture=True)
        )
        checked(
            daily_budget["status"] == "unconfigured" and daily_budget["recorded_permits"] == 0,
            "fresh PostgreSQL reported an unexpected daily budget",
        )
        trading_api_id = compose("ps", "-q", "trading-api", capture=True).strip()
        database_id = compose("ps", "-q", "postgres", capture=True).strip()
        initial_job = enqueue(origin, "before")
        compose("up", "-d", "--no-build", "--no-deps", "research-worker-offline")
        initial_result = completed_result(origin, initial_job)

        # Exercise artifact replacement with a different image identity and the same protocol.
        docker(
            "build",
            "--pull=false",
            "-t",
            candidate,
            "-",
            input=f"FROM {original}\nLABEL org.tradingbot.smoke-candidate={project}\n",
        )
        checked(
            image_id(original) != image_id(candidate), "candidate image identity did not change"
        )
        evaluation_id = image_id(images["evaluation"])
        compose("--profile", "research-offline", "stop", "research-worker-offline")
        queued = enqueue(origin, "replacement")
        env["TRADINGBOT_RESEARCH_IMAGE"] = candidate
        compose("up", "-d", "--no-build", "--no-deps", "--force-recreate", "research-worker-offline")
        candidate_result = completed_result(origin, queued)
        compose("--profile", "research-offline", "stop", "research-worker-offline")
        queued_again = enqueue(origin, "rollback")
        env["TRADINGBOT_RESEARCH_IMAGE"] = original
        compose("up", "-d", "--no-build", "--no-deps", "--force-recreate", "research-worker-offline")
        completed_result(origin, queued_again)
        checked(
            compose("ps", "-q", "trading-api", capture=True).strip() == trading_api_id,
            "Trading API was replaced",
        )
        checked(
            compose("ps", "-q", "postgres", capture=True).strip() == database_id,
            "PostgreSQL was replaced",
        )
        checked(image_id(images["evaluation"]) == evaluation_id, "evaluation artifact changed")
        checked(
            completed_result(origin, initial_job) == initial_result,
            "original result changed after rollback",
        )
        checked(
            completed_result(origin, queued) == candidate_result,
            "candidate result changed after rollback",
        )
        checked(
            request(origin, paper_path, 200) == paper_account,
            "paper account changed after worker rollback",
        )
        compose("--profile", "research-offline", "stop", "research-worker-offline")
        with tempfile.TemporaryDirectory(prefix="tradingbot-paper-archive-") as scratch:
            archive_root = Path(scratch)
            archive_root.chmod(0o755)
            env.update(
                TRADINGBOT_PAPER_ARCHIVE_DIR=str(archive_root),
                TRADINGBOT_RESEARCH_IDENTITY_ARCHIVE_DIR=str(archive_root),
            )
            registry_file = archive_root / registry["ref"]
            registry_file.write_bytes(registry_raw)
            registry_file.chmod(0o644)
            archive_job = enqueue(origin, "paper-profile", archive_root)
            try:
                compose("--profile", "paper-legacy", "up", "-d", "--no-build", "research-worker-archive")
                archive_receipt = completed_result(origin, archive_job)
                archive_result = archive_receipt["result"]
                checked(
                    archive_result["metadata"]["provenance"]["data_manifest"]
                    == archive_job["data_manifest"]
                    and "102.12345678" in archive_result["reports"]["TSLA"]["market_report"],
                    "paper archive input did not reach the isolated worker",
                )
                check_research_replay(compose, archive_root, archive_job, archive_receipt)
                recorded_calls = check_research_call_usage(
                    compose, archive_root, archive_job, archive_receipt
                )
            finally:
                compose("--profile", "paper-legacy", "stop", "research-worker-archive")
            try:
                scheduled_paper = check_scheduled_paper(compose, origin, archive_root, env, registry)
            finally:
                compose("--profile", "paper", "stop", *sorted(canonical_paper))
        compose("--profile", "evaluation", "run", "--rm", "--pull", "never", "evaluation")
        evaluation = json.loads(
            compose(
                "--profile",
                "evaluation",
                "run",
                "--rm",
                "--pull",
                "never",
                "evaluation",
                "doctor",
                capture=True,
            )
        )

        provenance = json.loads(
            docker(
                "run",
                "--rm",
                "--network",
                "none",
                "--entrypoint",
                "cat",
                original,
                "/opt/tradingbot/release-manifest.json",
                capture=True,
            )
        )
        observed = initial_result["result"]["metadata"]["provenance"]
        engine_pin = json.loads(
            (ROOT / "services/research/tradingbot/tradingagents_worker_lock.json").read_bytes()
        )
        checked(
            provenance["upstream_sha"] == observed["upstream_sha"] == engine_pin["source_commit"]
            and provenance["upstream_version"] == observed["upstream_version"] == engine_pin["ref"].removeprefix("v")
            and provenance["package_lock_sha256"] == engine_pin["package_lock_sha256"],
            "worker result and image must use the pinned TradingAgents engine",
        )
        checked(
            provenance["worker_version"] == observed["worker_version"], "worker version mismatch"
        )
        checked(
            provenance["research_result_schema_version"]
            in capabilities["research_result_schema_versions"],
            "image result protocol is unsupported",
        )
        print(
            json.dumps(
                {
                    "images": {name: image_id(tag) for name, tag in images.items()},
                    "candidate_research_image": image_id(candidate),
                    "research": provenance,
                    "evaluation": evaluation,
                    "control_capabilities": capabilities,
                    "paper_profile_archive_job_completed": archive_job["job_id"],
                    "paper_profile_call_observations": recorded_calls,
                    "scheduled_paper_dispatch": scheduled_paper,
                },
                indent=2,
            )
        )
    finally:
        compose(
            "--profile", "research-offline", "--profile", "evaluation", "--profile", "paper",
            "--profile", "paper-legacy", "--profile", "paper-review-cycles",
            "--profile", "paper-notifications", "down", "--volumes",
        )


if __name__ == "__main__":
    main()
