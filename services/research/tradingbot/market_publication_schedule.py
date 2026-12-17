"""Publish the market archive from Trading API's watchlist hourly inside Compose."""

import argparse
import subprocess
import sys
import time
from pathlib import Path
from threading import Thread

from tradingbot.follow_up_capture import capture_server
from tradingbot.publish_research_market import (
    COMPOSE_WATCHLIST_ORIGIN,
    MarketCollectionUnavailable,
    _read_collection,
    _read_collection_token,
)

INTERVAL_SECONDS = 3600
PUBLISH_OFFSET_SECONDS = 55 * 60
CAPTURE_TIMEOUT_SECONDS = 900
WATCHLIST_RETRY_SECONDS = 2


def _publish(arguments: list[str]) -> None:
    try:
        result = subprocess.run(
            [sys.executable, "-m", "tradingbot.publish_research_market", *arguments],
            check=False,
            timeout=CAPTURE_TIMEOUT_SECONDS,
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        print(f"Market publication failed ({type(exc).__name__})", file=sys.stderr)
        return
    print(f"Market publication exited with status {result.returncode}", file=sys.stderr)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--archive-root", type=Path, required=True)
    parser.add_argument("--watchlist-token-file", type=Path, required=True)
    parser.add_argument("--sec-contact-file", type=Path)
    parser.add_argument("--follow-up-port", type=int)
    parser.add_argument("--follow-up-token-file", type=Path)
    args = parser.parse_args(argv)
    archive = args.archive_root.resolve()
    if bool(args.follow_up_port) != bool(args.follow_up_token_file):
        parser.error("--follow-up-port and --follow-up-token-file must be configured together")
    token = _read_collection_token(args.watchlist_token_file)
    waiting = False
    while True:
        try:
            _read_collection(COMPOSE_WATCHLIST_ORIGIN, token)
            break
        except MarketCollectionUnavailable as exc:
            if not waiting:
                print(f"Waiting for the market watchlist: {exc}", file=sys.stderr)
                waiting = True
            time.sleep(WATCHLIST_RETRY_SECONDS)
    if args.follow_up_port:
        server = capture_server(
            ("0.0.0.0", args.follow_up_port), archive,
            token, _read_collection_token(args.follow_up_token_file),
            args.sec_contact_file,
        )
        Thread(target=server.serve_forever, daemon=True).start()

    disclosures = []
    if args.sec_contact_file:
        disclosures = [
            "--sec-capture", "/usr/local/bin/research-sec-capture",
            "--sec-contact-file", str(args.sec_contact_file),
        ]
    collection = [
        "--archive-root", str(archive), "--watchlist-api", COMPOSE_WATCHLIST_ORIGIN,
        "--watchlist-token-file", str(args.watchlist_token_file), *disclosures,
    ]
    while True:
        _publish(collection)
        delay = (PUBLISH_OFFSET_SECONDS - time.time()) % INTERVAL_SECONDS
        time.sleep(delay or INTERVAL_SECONDS)


if __name__ == "__main__":
    raise SystemExit(main())
