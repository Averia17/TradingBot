"""Verify the isolated Compose project and print its local image manifest."""

import argparse
import hashlib
import json
import os
import shlex
import socket
import subprocess
import time
from datetime import UTC, datetime, timedelta
from pathlib import Path
from secrets import token_hex
from urllib.error import HTTPError
from urllib.request import ProxyHandler, Request, build_opener
from uuid import uuid4

ROOT = Path(__file__).resolve().parents[2]
TRADING_TESTDATA = ROOT / "services/trading-api/tests/testdata"
HTTP = build_opener(ProxyHandler({}))
JOBS = "/v1/research/jobs"
PAPER_API_TOKEN = token_hex(32)


def checked(condition, message):
    if not condition:
        raise RuntimeError(message)


def request(origin, path, expected, body=None, *, timeout=3):
    payload = json.dumps(body).encode() if body is not None else None
    headers = {"Content-Type": "application/json"}
    if path.startswith("/v1/paper/"):
        headers["Authorization"] = "Bearer " + PAPER_API_TOKEN
    req = Request(origin + path, payload, headers)
    try:
        with HTTP.open(req, timeout=timeout) as response:
            status, raw = response.status, response.read()
    except HTTPError as exc:
        with exc:
            status, raw = exc.code, exc.read()
    statuses = expected if isinstance(expected, tuple) else (expected,)
    checked(status in statuses, f"{path} returned HTTP {status}, expected {expected}")
    return json.loads(raw) if raw else None


def enqueue(origin, label):
    portfolio = json.loads((TRADING_TESTDATA / "valid-portfolio.json").read_text(encoding="utf-8"))
    portfolio.update(
        snapshot_id=str(uuid4()), as_of=(datetime.now(UTC) - timedelta(seconds=5)).isoformat()
    )
    manifest = {"ref": f"offline/smoke/{label}", "sha256": "a" * 64}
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


def reject_incompatible_result(origin):
    job = enqueue(origin, "incompatible")
    lease = request(
        origin, JOBS + "/claim", 200, {"worker_id": "incompatible", "claim_id": str(uuid4())}
    )
    checked(lease["job_id"] == job["job_id"], "wrong job claimed")
    fixture = json.loads(
        (TRADING_TESTDATA / "valid-result-request.json").read_text(encoding="utf-8")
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

    entry = json.loads((ROOT / "services/research/tests/testdata/valid-paper-entry-schedule.json").read_bytes())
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
    tape = json.loads((Path(__file__).with_name("testdata") / "valid-paper-quote-tape.json").read_bytes())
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
    profile = ("--profile", "paper-notifications-direct")
    compose(*profile, "up", "-d", "--build" if build else "--no-build", "trade-events-paper-fill-relay-direct")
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


def check_cold_database_start(compose):
    # Start containers directly, as the engine does when restoring them.
    # Keep both database containers stopped until the API probes have failed.
    databases = ("postgres", "accounts-postgres")
    apis = ("trading-api", "trading-api-accounts")
    compose("create", "--no-build", *databases, "paper-internal-token", *apis)
    token = compose("ps", "--all", "-q", "paper-internal-token", capture=True).strip()
    docker("start", token)
    checked(docker("wait", token, capture=True).strip() == "0", "paper token initialization failed")
    ids = [compose("ps", "--all", "-q", service, capture=True).strip() for service in apis]

    def states():
        return [json.loads(row) for row in docker(
            "inspect", "--format", "{{json .State}}", *ids, capture=True,
        ).splitlines()]

    docker("start", *ids)
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        before = states()
        checked(all(state["Running"] for state in before), "API exited while waiting for PostgreSQL")
        if all(any(probe["ExitCode"] != 0 for probe in state["Health"]["Log"]) for state in before):
            checked(all(state["Health"]["Status"] != "healthy" for state in before), "API ready without PostgreSQL")
            break
        time.sleep(0.25)
    else:
        raise RuntimeError("did not observe both APIs waiting for PostgreSQL")
    compose("up", "-d", "--wait", "--wait-timeout", "60", "--no-build", *databases, *apis)
    after = states()
    checked(
        all(new["StartedAt"] == old["StartedAt"] and new["Health"]["Status"] == "healthy"
            for old, new in zip(before, after, strict=True)),
        "APIs did not become healthy in their original processes",
    )


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--skip-build", action="store_true", help="use the configured local image tags"
    )
    args = parser.parse_args()
    project = f"tradingbot-smoke-{uuid4().hex[:10]}"
    registry = ROOT / "services/research/examples/selection/identity-registry.json"
    env = os.environ | {
        "COMPOSE_PROFILES": "",
        "OPENAI_API_KEY": "",
        "TRADINGBOT_CONTROL_PORT": str(free_port()),
        "TRADINGBOT_PAPER_API_TOKEN": PAPER_API_TOKEN,
        "TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN": token_hex(32),
        "TRADINGBOT_RESEARCH_WORKER_TOKEN": token_hex(32),
        "TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256": hashlib.sha256(registry.read_bytes()).hexdigest(),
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

    def compose(*args, provider=False, **kwargs):
        files = ["-f", "deploy/research/compose.yaml"]
        if provider:
            files.extend(["-f", "deploy/research/provider.compose.yaml"])
        return docker("compose", "-p", project, *files, *args, env=env, **kwargs)

    def image_id(tag):
        return docker("image", "inspect", "--format", "{{.Id}}", tag, capture=True).strip()

    try:
        canonical_paper = {
            "research-worker", "research-paper-entry", "trading-api-paper-orders-identity",
        }
        paper_processes = canonical_paper | {"research-paper-review"}
        profiles = {
            "research": {"research-worker"},
            "paper": canonical_paper,
            "paper-entry": {"research-paper-entry"},
            "paper-review-cycles": {"research-paper-review"},
        }
        all_services = compose("--profile", "*", "config", "--services", capture=True).splitlines()
        checked(
            [service for service in all_services if service.startswith("research-worker")] == ["research-worker"],
            "Compose must expose exactly one research worker",
        )
        declared_profiles = set(compose("config", "--profiles", capture=True).splitlines())
        checked(
            declared_profiles.isdisjoint({"paper-legacy", "paper-identity", "paper-quote"})
            and "trading-api-paper-quote-pin" not in all_services,
            "legacy paper Compose entry points are still active",
        )
        checked(
            "paper-notifications" not in declared_profiles and "trade-events-postgres" not in all_services,
            "queued paper fill relay is still in the Compose model",
        )
        for profile, expected in profiles.items():
            services = set(compose("--profile", profile, "config", "--services", capture=True).splitlines())
            checked(
                services.intersection(paper_processes) == expected,
                f"{profile} enables unexpected research or paper processes",
            )
        for provider in (False, True):
            config = json.loads(compose(
                "--profile", "research", "config", "--format", "json", capture=True, provider=provider,
            ))
            worker = config["services"]["research-worker"]
            expected_networks = {"workers", "provider-egress"} if provider else {"workers"}
            checked(set(worker["networks"]) == expected_networks, "unexpected worker network access")
            checked(config["networks"]["workers"]["internal"], "worker network is not internal")
            checked(
                ("TRADINGBOT_RESEARCH_PROVIDER_CONFIG" in worker["environment"]) == provider,
                "unexpected provider configuration on the research worker",
            )
            checked(
                ("OPENAI_API_KEY" in worker["environment"]) == provider,
                "unexpected provider key on the research worker",
            )
            checked(
                ("TRADINGBOT_RESEARCH_WORKER_TOKEN" in worker["environment"]) == provider,
                "provider worker credential is not isolated to the provider overlay",
            )
            if provider:
                api_env = config["services"]["trading-api"]["environment"]
                checked(
                    api_env["TRADINGBOT_RESEARCH_WORKER_TOKEN"] == worker["environment"]["TRADINGBOT_RESEARCH_WORKER_TOKEN"]
                    and api_env["TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN"] != api_env["TRADINGBOT_RESEARCH_WORKER_TOKEN"],
                    "provider overlay must configure separate research scheduler and worker roles",
                )
            checked(
                worker["environment"]["TRADINGBOT_RESEARCH_ARCHIVE_ROOT"] == "/archive",
                "unexpected default archive root on the research worker",
            )
            mounts = {mount["target"]: mount for mount in worker["volumes"]}
            checked(mounts["/archive"]["read_only"], "worker archive is not read-only")
            checked(
                ("/opt/provider-home/.tradingagents" in mounts) == provider,
                "unexpected provider credentials mount on the research worker",
            )
        if not args.skip_build:
            compose("--profile", "research", "--profile", "evaluation", "--profile", "paper", "build")
        compose(
            "--profile", "paper", "--profile", "paper-review-cycles",
            "config", "--quiet",
        )
        cli_commands = (
            ("paper", ("orders", "--help")),
            ("paper", ("schedule-entry", "--help")),
            ("paper", ("schedule-review", "--help")),
            ("paper-check", ("--help",)),
            ("paper-memory", ("record-lesson", "--help")),
            ("paper-memory", ("correct-lesson", "--help")),
            ("paper-memory", ("lessons", "--help")),
            ("paper-nav", ("--help",)),
            ("paper-quote-pin", ("--help",)),
            ("paper-thesis-outcome", ("--help",)),
            ("paper-shadow-outcome", ("--help",)),
            ("research-replay-export", ("--help",)),
            ("research-schedule-coverage", ("--help",)),
            ("research-usage-export", ("--help",)),
            ("research-budget", ("--help",)),
        )
        commands = "\n".join(shlex.join((f"/usr/local/bin/{binary}", *args)) for binary, args in cli_commands)
        docker(
            "run", "--rm", "--network", "none", "--entrypoint", "/bin/sh",
            images["trading-api"], "-ec", commands,
        )
        check_cold_database_start(compose)
        capabilities = request(origin, "/v1/capabilities", 200)
        checked(not capabilities["research_job_call_budget"], "unexpected internal model quota")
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
        # Verify the packaged runtime across release image identities.
        docker(
            "build", "--pull=false", "-t", candidate, "-",
            input=f"FROM {original}\nLABEL org.tradingbot.smoke-candidate={project}\n",
        )
        checked(image_id(original) != image_id(candidate), "candidate image identity did not change")
        provenance = None
        for image in (original, candidate, original):
            observed = json.loads(docker(
                "run", "--rm", "--network", "none", "--entrypoint", "cat",
                image, "/opt/tradingbot/release-manifest.json", capture=True,
            ))
            if provenance is None:
                provenance = observed
            checked(observed == provenance, "release metadata changed during replacement")
            checked(
                docker("run", "--rm", "--network", "none", image, "doctor", capture=True),
                "packaged worker could not report its runtime",
            )
        checked(
            compose("ps", "-q", "trading-api", capture=True).strip() == trading_api_id,
            "Trading API was replaced",
        )
        checked(
            compose("ps", "-q", "postgres", capture=True).strip() == database_id,
            "PostgreSQL was replaced",
        )
        checked(request(origin, paper_path, 200) == paper_account, "paper account changed during image checks")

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

        engine_pin = json.loads(
            (ROOT / "services/research/tradingbot/tradingagents_worker_lock.json").read_bytes()
        )
        checked(
            provenance["upstream_sha"] == engine_pin["source_commit"]
            and provenance["upstream_version"] == engine_pin["ref"].removeprefix("v")
            and provenance["package_lock_sha256"] == engine_pin["package_lock_sha256"],
            "worker image must use the pinned TradingAgents engine",
        )
        checked(
            provenance["research_job_schema_version"] in capabilities["research_job_schema_versions"]
            and provenance["research_result_schema_version"] in capabilities["research_result_schema_versions"],
            "image research protocol is unsupported",
        )
        print(
            json.dumps(
                {
                    "images": {name: image_id(tag) for name, tag in images.items()},
                    "candidate_research_image": image_id(candidate),
                    "research": provenance,
                    "evaluation": evaluation,
                    "control_capabilities": capabilities,
                },
                indent=2,
            )
        )
    finally:
        compose(
            "--profile", "research", "--profile", "evaluation", "--profile", "paper",
            "--profile", "paper-review-cycles",
            "--profile", "paper-notifications-direct", "down", "--volumes",
        )


if __name__ == "__main__":
    main()
