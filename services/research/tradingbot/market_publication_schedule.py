"""Publish the PAPER and production market archives hourly inside Compose."""

import argparse
import subprocess
import sys
import time
from pathlib import Path

from tradingbot.publish_research_market import COMPOSE_WATCHLIST_ORIGIN

INTERVAL_SECONDS = 3600
PUBLISH_OFFSET_SECONDS = 55 * 60
CAPTURE_TIMEOUT_SECONDS = 900


def _publish(name: str, arguments: list[str]) -> bool:
    try:
        result = subprocess.run(
            [sys.executable, "-m", "tradingbot.publish_research_market", *arguments],
            check=False,
            timeout=CAPTURE_TIMEOUT_SECONDS,
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        print(f"{name} market publication failed ({type(exc).__name__})", file=sys.stderr)
        return False
    print(f"{name} market publication exited with status {result.returncode}", file=sys.stderr)
    return result.returncode == 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--archive-root", type=Path, required=True)
    parser.add_argument("--watchlist-token-file", type=Path, required=True)
    parser.add_argument("--portfolio-descriptor", type=Path, required=True)
    parser.add_argument("--portfolio-registry-ref", required=True)
    parser.add_argument("--portfolio-registry-sha256", required=True)
    parser.add_argument("--portfolio-watchlist", required=True)
    parser.add_argument("--sec-contact-file", type=Path)
    parser.add_argument("--once", action="store_true")
    args = parser.parse_args(argv)
    archive = args.archive_root.resolve()
    portfolio = archive / args.portfolio_descriptor
    if not portfolio.resolve().is_relative_to(archive):
        parser.error("--portfolio-descriptor must be inside --archive-root")

    disclosures = []
    if args.sec_contact_file:
        disclosures = [
            "--sec-capture", "/usr/local/bin/research-sec-capture",
            "--sec-contact-file", str(args.sec_contact_file),
        ]
    paper = [
        "--archive-root", str(archive), "--watchlist-api", COMPOSE_WATCHLIST_ORIGIN,
        "--watchlist-token-file", str(args.watchlist_token_file), *disclosures,
    ]
    production = [
        "--descriptor", str(portfolio), "--registry-ref", args.portfolio_registry_ref,
        "--registry-sha256", args.portfolio_registry_sha256, "--watchlist", args.portfolio_watchlist,
        *disclosures,
    ]
    while True:
        paper_ok = _publish("PAPER", paper)
        production_ok = _publish("Production", production)
        if args.once:
            return int(not (paper_ok and production_ok))
        delay = (PUBLISH_OFFSET_SECONDS - time.time()) % INTERVAL_SECONDS
        time.sleep(delay or INTERVAL_SECONDS)


if __name__ == "__main__":
    raise SystemExit(main())
