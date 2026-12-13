"""Research CLI. No wallet, swap, submit, signing or live command exists."""

import argparse
import hashlib
import json
import os
import subprocess
import sys
from contextlib import suppress
from datetime import UTC, datetime, timedelta
from importlib.metadata import PackageNotFoundError, version
from pathlib import Path

from tradingbot.adapters.tradingagents import UpstreamCompatibilityError
from tradingbot.adapters.tradingagents_cli import TradingAgentsCLIError
from tradingbot.contracts import DecisionBatch, PortfolioSnapshot
from tradingbot.upstream import UpstreamError

_MAX_WALLET_SNAPSHOT_CHARS = 256 << 10
_WALLET_SNAPSHOT_MAX_AGE = timedelta(seconds=30)


class WalletPortfolioError(ValueError):
    """The wallet snapshot on stdin cannot be used for fresh research."""


def write_json(path: Path, value) -> None:
    path.write_text(json.dumps(value, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")


def save_run(output: Path, batch, reports, book, metadata) -> None:
    output.mkdir(parents=True, exist_ok=False)
    write_json(output / "portfolio.json", book.model_dump(mode="json"))
    write_json(output / "reports.json", reports)
    write_json(output / "intents.json", batch.model_dump(mode="json"))
    write_json(output / "metadata.json", metadata)


def _upstream_report(args) -> None:
    from tradingbot.adapters.tradingagents_cli import run_report

    args.output.mkdir(parents=True, exist_ok=False)
    pending = args.output / ".report.json.tmp"
    destination = args.output / "report.json"
    try:
        report = run_report(args.binary, model=args.model, prompt=args.prompt)
        write_json(pending, report)
        pending.replace(destination)
    except BaseException:
        with suppress(OSError):
            pending.unlink(missing_ok=True)
            args.output.rmdir()
        raise
    print(json.dumps({"report": str(destination.resolve())}))


def analyze(args):
    # Validate user inputs and paths BEFORE any model or market request.
    from_wallet = args.portfolio == Path("-")
    if from_wallet:
        raw = sys.stdin.read(_MAX_WALLET_SNAPSHOT_CHARS + 1)
        if not raw or len(raw) > _MAX_WALLET_SNAPSHOT_CHARS:
            raise WalletPortfolioError("wallet portfolio snapshot is missing or too large")
    else:
        raw = args.portfolio.read_text(encoding="utf-8-sig")
    book = PortfolioSnapshot.model_validate_json(raw)
    now = datetime.now(UTC)
    if from_wallet and now - book.as_of >= _WALLET_SNAPSHOT_MAX_AGE:
        raise WalletPortfolioError("wallet portfolio snapshot is stale")
    date = args.date or book.as_of.date().isoformat()
    if date != book.as_of.date().isoformat():
        raise ValueError("analysis date must match portfolio snapshot date")
    if book.as_of > now:
        raise ValueError("portfolio snapshot cannot be in the future")
    symbols = args.symbols
    if len(set(symbols)) != len(symbols) or any(
        not symbol.isascii() or not symbol.isalnum() or symbol != symbol.upper()
        for symbol in symbols
    ):
        raise ValueError("use unique uppercase US equity symbols")
    if args.output.exists():
        raise FileExistsError("run output already exists; choose a new path")
    from tradingbot.adapters.tradingagents import create_runtime
    from tradingbot.adapters.tradingagents_worker import configured_runtime
    from tradingbot.budget import CallBudget, capture_usage
    from tradingbot.prepared_analysis import load_prepared_reports
    from tradingbot.research import create_decisions

    overrides = json.loads(args.config.read_text(encoding="utf-8-sig")) if args.config else None
    if (args.data_archive is None) != (args.data_sha256 is None):
        raise ValueError("prepared analysis requires --data-archive and --data-sha256 together")
    snapshot = None
    if args.data_archive is not None:
        snapshot, reports = load_prepared_reports(args.data_archive, args.data_sha256, book, symbols)
    budget = CallBudget(args.max_calls)
    runtime = create_runtime(overrides, budget=budget)
    upstream = configured_runtime()
    with capture_usage(args.usage_output, budget, "provider_reported"):
        if snapshot is None:
            with budget.role("research"):
                reports = runtime.collect_reports(symbols, date, book)
        with budget.role("portfolio_allocator"):
            batch = create_decisions(runtime, reports, book)
    metadata = budget.summary() | {
        "source_mode": "upstream_date_research",
        "analysis_date": date,
        "models": {
            key: runtime.config[key] for key in ("llm_provider", "quick_think_llm", "deep_think_llm")
        } | {"reasoning_effort": runtime.config["openai_reasoning"]},
        "config_sha256": hashlib.sha256(
            json.dumps({"config": runtime.config, "routes": runtime.routes}, sort_keys=True).encode()
        ).hexdigest(),
        "upstream_version": upstream.version,
        "upstream_sha": upstream.commit,
        "intraday_pit_verified": False,
        "alpha_measured": False,
    }
    if snapshot is not None:
        metadata |= {
            "source_mode": "prepared_archive_research",
            "snapshot_sha256": snapshot.sha256,
            "archive_sha256": snapshot.archive.sha256,
            "archive_source_mode": snapshot.source_mode,
        }
    save_run(args.output, batch, reports, book, metadata)
    return batch


def _identity_pin(args) -> dict[str, str] | None:
    if (args.identity_registry_ref is None) != (args.identity_registry_sha256 is None):
        raise ValueError("provide both identity registry reference and SHA-256")
    if args.identity_registry_ref is None:
        return None
    return {"ref": args.identity_registry_ref, "sha256": args.identity_registry_sha256}


def _provider_login() -> int:
    from tradingbot.adapters.tradingagents_worker import configured_runtime

    runtime = configured_runtime()
    home = Path(os.environ.get("TRADINGAGENTS_HOME") or Path.home() / ".tradingagents")
    if not home.is_absolute():
        raise ValueError("TRADINGAGENTS_HOME must be absolute")
    env = {
        name: os.environ[name]
        for name in ("PATH", "HOME", "USERPROFILE", "SystemRoot", "WINDIR", "TMPDIR", "TMP", "TEMP")
        if name in os.environ
    }
    env.update(TRADINGAGENTS_HOME=str(home), TRADINGAGENTS_NO_UPDATE_CHECK="1", TRADINGAGENTS_SYNC="off")
    return subprocess.run(
        [str(runtime.node), str(runtime.source / "dist/cli/main.js"), "login", "chatgpt"],
        env=env, check=False,
    ).returncode


def _worker_token() -> str | None:
    token = os.getenv("TRADINGBOT_RESEARCH_WORKER_TOKEN")
    path = os.getenv("TRADINGBOT_RESEARCH_WORKER_TOKEN_FILE")
    if not path:
        return token
    if token:
        raise ValueError("Configure one source for the research worker token")
    with Path(path).open("rb") as source:
        raw = source.read(67)
    if len(raw) > 66:
        raise ValueError("Invalid research worker token file")
    token = raw.removesuffix(b"\n").removesuffix(b"\r").decode("ascii")
    if not token:
        raise ValueError("Invalid research worker token file")
    return token


def _serve_worker(args) -> None:
    import logging
    import signal
    from threading import Event

    from tradingbot.worker import load_provider_config, run_worker

    registry = _identity_pin(args)
    provider_config = load_provider_config(args.provider_config) if args.provider_config else None
    stop = Event()

    def request_stop(_signum, _frame):
        stop.set()

    handlers = {
        signum: signal.signal(signum, request_stop) for signum in (signal.SIGINT, signal.SIGTERM)
    }
    try:
        logging.basicConfig(level=logging.INFO)
        run_worker(
            args.control_url,
            args.worker_id,
            stop=stop,
            poll_interval=args.poll_interval,
            heartbeat_interval=args.heartbeat_interval,
            request_timeout=args.request_timeout,
            archive_root=args.archive_root,
            identity_registry=registry,
            provider_config=provider_config,
            worker_token=_worker_token(),
        )
    finally:
        for signum, handler in handlers.items():
            signal.signal(signum, handler)


def main(argv=None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    schema = commands.add_parser("schema", help="Export the exact research JSON contract")
    schema.add_argument("--output", type=Path, required=True)
    schema.add_argument(
        "--document", choices=("decision-batch", "llm-usage", "perp-screen", "short-signal"),
        default="decision-batch",
    )
    commands.add_parser("doctor", help="Verify the pinned worker without credentials")
    commands.add_parser("provider-login", help="Sign in the worker's pinned ChatGPT provider")
    worker = commands.add_parser("worker", help="Poll Trading API for prepared-provider research")
    worker.add_argument("--control-url", default="http://127.0.0.1:8080", help="Trading API origin")
    worker.add_argument("--worker-id", help="Worker identity (generated by default)")
    worker.add_argument(
        "--archive-root",
        type=Path,
        default=os.getenv("TRADINGBOT_RESEARCH_ARCHIVE_ROOT") or None,
        help="Require verified local data manifests under this directory",
    )
    worker.add_argument(
        "--identity-registry-ref", default=os.getenv("TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF") or None,
        help="Owner-approved archive-relative registry",
    )
    worker.add_argument(
        "--identity-registry-sha256", default=os.getenv("TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256") or None,
        help="Owner-approved registry SHA-256",
    )
    worker.add_argument(
        "--provider-config", type=Path,
        default=os.getenv("TRADINGBOT_RESEARCH_PROVIDER_CONFIG") or None,
        help="Owner-approved model configuration",
    )
    worker.add_argument(
        "--poll-interval", type=float, default=1, help="Polling interval in seconds"
    )
    worker.add_argument(
        "--heartbeat-interval", type=float, default=10, help="Maximum heartbeat interval in seconds"
    )
    worker.add_argument(
        "--request-timeout", type=float, default=5, help="Trading API HTTP timeout in seconds"
    )
    historical = commands.add_parser(
        "historical-step", help="Read one synthetic historical step from stdin"
    )
    historical.add_argument("--archive-root", type=Path, required=True)
    historical.add_argument("--usage-output", type=Path, help="Write local model-callback evidence")
    historical.add_argument("--identity-registry-ref", help="Owner-approved archive-relative registry")
    historical.add_argument("--identity-registry-sha256", help="Owner-approved registry SHA-256")
    identity_audit = commands.add_parser(
        "verify-identity-export", help="Recompute the stable identity projection from a Go export"
    )
    identity_audit.add_argument("--input", type=Path, required=True)
    identity_audit.add_argument("--input-sha256", required=True)
    identity_audit.add_argument("--archive-root", type=Path, required=True)
    identity_audit.add_argument("--identity-registry-ref", required=True)
    identity_audit.add_argument("--identity-registry-sha256", required=True)
    identity_review = commands.add_parser(
        "prepare-identity-review", help="Prepare a frozen stable paper review from local Go receipts"
    )
    identity_review.add_argument("--paper-cli", type=Path, required=True)
    identity_review.add_argument("--archive-root", type=Path, required=True)
    identity_review.add_argument("--account", required=True)
    identity_review.add_argument("--order", required=True)
    identity_review.add_argument("--as-of", required=True, help="Frozen RFC 3339 cutoff")
    identity_review.add_argument("--policy", type=Path, required=True)
    identity_review.add_argument("--marks", type=Path, required=True)
    for reference in ("data-manifest", "identity-registry", "quote-tape"):
        identity_review.add_argument(f"--{reference}-ref", required=True)
        identity_review.add_argument(f"--{reference}-sha256", required=True)
    identity_review.add_argument("--max-llm-calls", type=int, help="Required for offline review jobs")
    prepared = commands.add_parser(
        "prepare-research", help="Collect equity prices and merge pinned issuer archives"
    )
    prepared.add_argument("--symbols", nargs="+", required=True)
    prepared.add_argument("--source", action="append", nargs=2, required=True, metavar=("PATH", "SHA256"))
    prepared.add_argument("--cash-usd", default="1000", help="Cash for the virtual research portfolio")
    prepared.add_argument("--output", type=Path, required=True)
    capture = commands.add_parser(
        "capture-market", help="Capture a normalized HTTPS equity feed for scheduled research"
    )
    capture.add_argument("--archive-root", type=Path, required=True)
    capture.add_argument("--output", required=True, help="New directory relative to the archive root")
    capture.add_argument("--url", required=True, help="Owner-approved HTTPS normalized market source")
    capture.add_argument("--provider", required=True, help="Source name in the pinned registry")
    capture.add_argument("--security-id", action="append", required=True)
    capture.add_argument("--identity-registry-ref", required=True)
    capture.add_argument("--identity-registry-sha256", required=True)
    capture.add_argument("--max-bar-age-seconds", type=int, required=True)
    capture.add_argument("--manifest-ref", help="Optional existing local PIT capture manifest")
    capture.add_argument("--manifest-sha256")
    real = commands.add_parser(
        "analyze", help="Run actual TradingAgents; requires provider API credentials"
    )
    real.add_argument("--portfolio", type=Path, required=True, help="Portfolio JSON file, or '-' for a fresh wallet snapshot from stdin")
    real.add_argument("--symbols", nargs="+", required=True)
    real.add_argument("--date")
    real.add_argument("--config", type=Path)
    real.add_argument("--data-archive", type=Path, help="Read market, filing and news evidence from a local archive")
    real.add_argument("--data-sha256", help="SHA-256 of the exact prepared archive bytes")
    real.add_argument("--max-calls", type=int, help="Optional ceiling for an experiment")
    real.add_argument("--output", type=Path, required=True)
    real.add_argument("--usage-output", type=Path, help="Write local model-callback evidence")
    upstream_report = commands.add_parser(
        "upstream-report", help="Run the pinned TradingAgents CLI for a standalone research report"
    )
    upstream_report.add_argument("--binary", type=Path, required=True)
    upstream_report.add_argument("--model", required=True, metavar="PROVIDER/MODEL")
    upstream_report.add_argument("--prompt", required=True)
    upstream_report.add_argument("--output", type=Path, required=True)
    perp = commands.add_parser("perp-research", help="Select a perpetual entry for research")
    perp.add_argument("--study", type=Path, required=True)
    perp.add_argument("--screen-binary", type=Path, required=True)
    perp.add_argument("--config", type=Path)
    perp.add_argument(
        "--max-calls", type=int, choices=range(1, 65), metavar="1-64", help="Optional ceiling for an experiment"
    )
    perp.add_argument("--usage-output", type=Path)
    equity = commands.add_parser("equity-theses", help="Forecast underlying equities for route research")
    equity.add_argument("--route-binary", type=Path, required=True)
    equity.add_argument("--study", type=Path, required=True)
    equity.add_argument("--archive-root", type=Path, required=True)
    for reference in ("data-manifest", "identity-registry"):
        equity.add_argument(f"--{reference}-ref", required=True)
        equity.add_argument(f"--{reference}-sha256", required=True)
    equity.add_argument("--config", type=Path)
    equity.add_argument("--usage-output", type=Path)
    equity.add_argument("--output", type=Path, required=True)
    equity.add_argument(
        "--recommend-route", action="store_true",
        help="Evaluate the saved forecasts with equity-route and include a research short signal when selected",
    )
    args = parser.parse_args(argv)
    try:
        if args.command == "schema":
            from tradingbot.llm_usage import LLMUsageReport

            if args.document == "perp-screen":
                from tradingbot.perp_research import PerpScreen

                document = PerpScreen
            elif args.document == "short-signal":
                from tradingbot.equity_thesis import ShortSignal

                document = ShortSignal
            else:
                document = LLMUsageReport if args.document == "llm-usage" else DecisionBatch
            args.output.parent.mkdir(parents=True, exist_ok=True)
            write_json(args.output, document.model_json_schema(mode="serialization"))
        elif args.command == "doctor":
            components = {}
            for name in ("self-custody-ai-trader", "nautilus_trader"):
                try:
                    components[name] = version(name)
                except PackageNotFoundError:
                    components[name] = "not installed"
            from tradingbot.tradingagents_worker_runtime import (
                ADAPTER_CONTRACT,
                verify_worker_runtime,
            )

            runtime = verify_worker_runtime()
            adapter = {
                "compatible": True,
                "adapter_contract": ADAPTER_CONTRACT,
                "version": runtime.version,
                "source_commit": runtime.commit,
                "node_version": runtime.node_version,
            }
            components["tradingagents"] = adapter["version"]
            components["tradingagents_adapter"] = adapter
            print(json.dumps(components, indent=2))
        elif args.command == "perp-research":
            from tradingbot.perp_research import run_perp_research

            print(json.dumps(run_perp_research(args), indent=2, ensure_ascii=True))
        elif args.command == "equity-theses":
            from tradingbot.equity_thesis import run_equity_theses

            print(json.dumps(run_equity_theses(args), indent=2))
        elif args.command == "upstream-report":
            _upstream_report(args)
        elif args.command == "provider-login":
            return _provider_login()
        elif args.command == "worker":
            _serve_worker(args)
        elif args.command == "historical-step":
            from tradingbot.historical_step import MAX_STEP_BYTES, run_historical_step

            data = sys.stdin.buffer.read(MAX_STEP_BYTES + 1)
            result = run_historical_step(
                data, args.archive_root, usage_output=args.usage_output,
                owner_identity_registry=_identity_pin(args),
            )
            print(json.dumps(result, sort_keys=True, separators=(",", ":")))
        elif args.command == "verify-identity-export":
            from tradingbot.identity_audit import MAX_IDENTITY_EXPORT_BYTES, audit_identity_export

            with args.input.open("rb") as stream:
                data = stream.read(MAX_IDENTITY_EXPORT_BYTES + 1)
            registry = {"ref": args.identity_registry_ref, "sha256": args.identity_registry_sha256}
            result = audit_identity_export(data, args.input_sha256, args.archive_root, registry)
            print(json.dumps(result, sort_keys=True, separators=(",", ":")))
        elif args.command == "prepare-identity-review":
            from tradingbot.prepare_identity_review import prepare_from_args

            print(json.dumps(prepare_from_args(args), separators=(",", ":")))
        elif args.command == "capture-market":
            from tradingbot.capture_market_archive import capture_from_args

            print(json.dumps(capture_from_args(args), separators=(",", ":")))
        elif args.command == "prepare-research":
            from tradingbot.prepare_research import prepare

            if args.output.exists():
                raise FileExistsError("prepared output already exists; choose a new path")
            sources = [(Path(path), digest) for path, digest in args.source]
            book, archive = prepare(args.symbols, sources, args.cash_usd)
            args.output.mkdir(parents=True, exist_ok=False)
            archive_path = args.output / "data-archive.json"
            write_json(archive_path, archive)
            write_json(args.output / "portfolio.json", book.model_dump(mode="json"))
            print(json.dumps({
                "as_of": book.as_of.isoformat(),
                "archive_sha256": hashlib.sha256(archive_path.read_bytes()).hexdigest(),
                "records": len(archive["records"]),
            }))
        else:
            batch = analyze(args)
            print(batch.model_dump_json(indent=2))
            print(f"Artifacts: {args.output.resolve()}", file=sys.stderr)
    except (UpstreamCompatibilityError, UpstreamError) as exc:
        print(f"Upstream compatibility check failed: {exc}", file=sys.stderr)
        return 2
    except TradingAgentsCLIError as exc:
        print(f"TradingAgents report failed: {exc}", file=sys.stderr)
        return 2
    except WalletPortfolioError as exc:
        print(f"Research run failed: {exc}.", file=sys.stderr)
        return 2
    except (OSError, ValueError, RuntimeError) as exc:
        print(
            f"Research run failed ({type(exc).__name__}); no execution is possible.",
            file=sys.stderr,
        )
        return 2
    return 0
