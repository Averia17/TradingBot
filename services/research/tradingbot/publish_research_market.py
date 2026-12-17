"""Refresh Yahoo market observations in a pinned portfolio research archive."""

import argparse
import hashlib
import ipaddress
import json
import os
import re
import sys
from collections.abc import Callable, Sequence
from datetime import UTC, datetime, timedelta
from http.client import HTTPConnection, HTTPException
from pathlib import Path
from tempfile import TemporaryDirectory
from typing import Annotated, Literal
from urllib.parse import urlsplit
from zoneinfo import ZoneInfo

from pydantic import Field

from tradingbot.contracts import Contract
from tradingbot.earnings_observations import archive_earnings, earnings_near
from tradingbot.market_capture import capture_benchmark, capture_market
from tradingbot.prepared_analysis import build_prepared_reports, check_prepared_completion_size
from tradingbot.research_disclosures import DisclosureCaptureError, collect_disclosures
from tradingbot.security_identity import (
    RegistryEntry,
    SecurityBinding,
    _distinct_bindings,
    _resolve_entry,
    load_identity_registry,
    project_identity_snapshot,
)
from tradingbot.snapshots import (
    MAX_ARCHIVE_BYTES,
    ArchiveRecord,
    ArchiveReference,
    _Archive,
    decode_pinned_json,
    load_snapshot,
    read_pinned_bytes,
    read_pinned_json,
)

_MAX_DESCRIPTOR_BYTES = 256 << 10
_PRICE_PROVIDER = "yahoo-finance"
_COLLECTION_PATH = "/v1/research/portfolio-watchlist/collection"
_MAX_COLLECTION_BYTES = 16 << 10
COMPOSE_WATCHLIST_ORIGIN = "http://market-watchlist-api:8080"


def _loopback(hostname: str) -> bool:
    try:
        return ipaddress.ip_address(hostname).is_loopback
    except ValueError:
        return False


class MarketCollection(Contract):
    schema_version: Literal["1.0"]
    watchlist_revision: Annotated[int, Field(strict=True, ge=0)]
    account_version: Annotated[int, Field(strict=True, ge=1)]
    input_ref: Annotated[str, Field(pattern=r"^[A-Za-z0-9][A-Za-z0-9._/-]{0,511}$")]
    identity_registry: ArchiveReference
    securities: Annotated[tuple[SecurityBinding, ...], Field(max_length=30)]


class MarketCollectionUnavailable(ValueError):
    """The watchlist could not be read because the service is unavailable."""


def _read_collection(origin: str, token: str) -> MarketCollection:
    endpoint = urlsplit(origin)
    if (
        endpoint.scheme != "http" or endpoint.username is not None
        or endpoint.path not in ("", "/") or endpoint.query or endpoint.fragment
        or not endpoint.hostname
        or (origin != COMPOSE_WATCHLIST_ORIGIN and not _loopback(endpoint.hostname))
    ):
        raise ValueError("watchlist API must use numeric loopback or the Compose Trading API origin")
    connection = HTTPConnection(endpoint.hostname, endpoint.port, timeout=8)
    try:
        connection.request("GET", _COLLECTION_PATH, headers={"Authorization": f"Bearer {token}"})
        with connection.getresponse() as response:
            if 500 <= response.status < 600:
                raise MarketCollectionUnavailable(f"watchlist service unavailable (HTTP {response.status})")
            if response.status != 200 or response.headers.get_content_type() != "application/json":
                raise ValueError(f"watchlist API did not return collection JSON (HTTP {response.status})")
            raw = response.read(_MAX_COLLECTION_BYTES + 1)
    except (HTTPException, OSError) as exc:
        raise MarketCollectionUnavailable("watchlist API connection failed") from exc
    finally:
        connection.close()
    if len(raw) > _MAX_COLLECTION_BYTES:
        raise ValueError("watchlist API response exceeds the byte limit")
    try:
        scope = MarketCollection.model_validate(decode_pinned_json(raw))
    except ValueError as exc:
        raise ValueError("watchlist API returned an invalid collection scope") from exc
    if any(part in {"", ".", ".."} for part in scope.input_ref.split("/")):
        raise ValueError("watchlist API returned an invalid input descriptor path")
    return scope


def _read_collection_token(path: Path) -> str:
    if not path.is_file():
        raise ValueError("watchlist token must be a regular file")
    with path.open("rb") as stream:
        raw = stream.read(67)
    if len(raw) >= 67 or not re.fullmatch(rb"[0-9a-f]{64}", raw.strip()):
        raise ValueError("invalid watchlist token file")
    return raw.strip().decode("ascii")


def _read_descriptor(path: Path) -> bytes:
    if not path.is_file() or path.is_symlink():
        raise ValueError("research input descriptor must be a regular file")
    with path.open("rb") as stream:
        raw = stream.read(_MAX_DESCRIPTOR_BYTES + 1)
    if len(raw) > _MAX_DESCRIPTOR_BYTES:
        raise ValueError("research input descriptor exceeds the document limit")
    return raw


def _encode(value: dict) -> bytes:
    return json.dumps(value, ensure_ascii=True, separators=(",", ":")).encode("ascii") + b"\n"


def _write_synced(path: Path, raw: bytes) -> None:
    with path.open("wb") as stream:
        stream.write(raw)
        stream.flush()
        os.fsync(stream.fileno())


def _same_daily_session(previous: ArchiveRecord, replacement: ArchiveRecord) -> bool:
    if previous.provider != _PRICE_PROVIDER or previous.record_id != "completed-daily-technical":
        return False
    exchange = ZoneInfo("America/New_York")
    session = previous.payload.get("session_date")
    return all(
        row.payload.get("event_time_basis") == "daily_bar_label"
        and row.payload.get("session_date") == session
        and row.event_time.astimezone(exchange).date().isoformat() == session
        for row in (previous, replacement)
    )


def _publish_market(
    root: Path,
    scope: MarketCollection,
    check_collection: Callable[[], None],
    *,
    collect_sec: Callable[[Path, Sequence[RegistryEntry], set[str]], Sequence[ArchiveRecord]] | None = None,
) -> ArchiveReference:
    """Publish market evidence for one Trading API watchlist revision."""
    bindings = _distinct_bindings(scope.securities)
    registry_pin = scope.identity_registry
    descriptor = root / scope.input_ref
    if not descriptor.parent.resolve(strict=True).is_relative_to(root):
        raise ValueError("market collection descriptor is outside the archive root")
    original = _read_descriptor(descriptor)
    settings = decode_pinned_json(original)
    if not isinstance(settings, dict) or settings.get("schema_version") != "0.1":
        raise ValueError("unsupported research input descriptor")
    max_age_hours = settings.get("max_market_age_hours")
    if type(max_age_hours) is not int or not 1 <= max_age_hours <= 168:
        raise ValueError("maximum market age must be between 1 and 168 hours")
    old_pin = ArchiveReference.model_validate(settings.get("data_manifest"))
    document = read_pinned_json(root, old_pin)
    archive = _Archive.model_validate(document)
    if archive.schema_version != "0.2" or archive.source_mode != "local_archive":
        raise ValueError("market publication requires an identity-bound local archive version 0.2")
    registry = load_identity_registry(root, registry_pin)
    cutoff = datetime.now(UTC)
    entries = [_resolve_entry(registry.entries, binding, cutoff) for binding in bindings]
    for entry in entries:
        if _PRICE_PROVIDER not in entry.record_providers:
            raise ValueError(f"{entry.symbol}: Yahoo market data is not approved by the registry")

    replacements: dict[tuple[str, str, str, str], ArchiveRecord] = {}
    previous_by_key = {item.key(): item for item in archive.records}
    trades: list[ArchiveRecord] = []
    urgent_disclosures: set[str] = set()
    for binding in bindings:
        trade, technical = capture_market(binding.symbol)
        previous = previous_by_key.get(technical.key())
        if previous is not None and previous.payload.get("security_id") != binding.security_id:
            previous = None
        technical = archive_earnings(technical, trade, previous)
        if earnings_near(technical):
            urgent_disclosures.add(binding.symbol)
        trades.append(trade)
        for item in (trade, technical):
            updated = item.model_copy(
                update={
                    "payload": item.payload | {"security_id": binding.security_id},
                }
            )
            replacements[item.key()] = updated

    benchmark = capture_benchmark()
    if benchmark is not None:
        replacements[benchmark.key()] = benchmark

    try:
        disclosures = collect_sec(root, entries, urgent_disclosures) if collect_sec is not None else ()
    except DisclosureCaptureError as exc:
        # The complete batch must pass the prepared evidence check before it is published.
        print(f"{exc}. Checking previously archived disclosures.", file=sys.stderr)
        disclosures = ()
    cutoff = datetime.now(UTC)
    for trade in trades:
        if cutoff - trade.event_time > timedelta(hours=max_age_hours):
            raise ValueError(f"{trade.symbol}: latest regular market price is stale")
    retained: set[tuple[str, str, str, str]] = set()
    for previous in archive.records:
        replacement = replacements.get(previous.key())
        if replacement is None:
            continue
        same_identity = previous.payload.get("security_id") == replacement.payload.get("security_id")
        if same_identity and replacement.event_time < previous.event_time and _same_daily_session(previous, replacement):
            # Yahoo can relabel a completed session from the market open to local midnight.
            retained.add(previous.key())
            print(f"{previous.symbol}: keeping archived daily bar for {previous.payload['session_date']}", file=sys.stderr)
        elif not same_identity or replacement.event_time < previous.event_time:
            raise ValueError(
                f"{previous.symbol}: market replacement changes identity or moves backwards"
            )
    for key in retained:
        del replacements[key]

    records = [
        raw
        for raw, item in zip(document["records"], archive.records, strict=True)
        if item.key() not in replacements
    ]
    original_revisions = {(item.key(), item.revision) for item in archive.records}
    records.extend(
        item.model_dump(mode="json")
        for item in disclosures if (item.key(), item.revision) not in original_revisions
    )
    records.extend(item.model_dump(mode="json") for item in replacements.values())
    raw = _encode({"schema_version": "0.2", "source_mode": "local_archive", "records": records})
    if len(raw) > MAX_ARCHIVE_BYTES:
        raise ValueError("market archive exceeds the document limit")
    digest = hashlib.sha256(raw).hexdigest()
    pin = ArchiveReference(ref=f"market-{digest}.json", sha256=digest)
    new_settings = settings | {
        "data_manifest": pin.model_dump(mode="json"),
        "research_scope": {
            "watchlist_revision": scope.watchlist_revision,
            "securities": [binding.model_dump(mode="json") for binding in bindings],
        },
    }
    encoded_settings = _encode(new_settings)
    if len(encoded_settings) > _MAX_DESCRIPTOR_BYTES:
        raise ValueError("updated research input descriptor exceeds the document limit")

    with TemporaryDirectory(dir=root) as staging:
        draft = Path(staging) / pin.ref
        _write_synced(draft, raw)
        publish = os.rename if os.name == "nt" else os.link
        try:
            publish(draft, root / pin.ref)
        except FileExistsError:
            read_pinned_bytes(root, pin)
        snapshot = load_snapshot(root, pin, cutoff, visibility="locally_ingested")
        projected = project_identity_snapshot(snapshot, registry, registry_pin, bindings)
        if not set(replacements).union(retained) <= {item.key() for item in projected.records}:
            raise ValueError(
                "prepared market observations are unavailable for the pinned watchlist"
            )
        reports = build_prepared_reports(projected, [binding.symbol for binding in bindings])
        check_prepared_completion_size(reports)
        check_collection()
        descriptor_draft = Path(staging) / "descriptor.json"
        _write_synced(descriptor_draft, encoded_settings)
        if _read_descriptor(descriptor) != original:
            raise ValueError("research input descriptor changed during market capture")
        descriptor_draft.replace(descriptor)
    return pin


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--watchlist-api", required=True, help="Trading API loopback or Compose origin for collection"
    )
    parser.add_argument("--archive-root", type=Path, required=True)
    parser.add_argument("--watchlist-token-file", type=Path, required=True)
    parser.add_argument("--sec-capture", type=Path)
    parser.add_argument("--sec-contact-file", type=Path)
    args = parser.parse_args(argv)
    if bool(args.sec_capture) != bool(args.sec_contact_file):
        parser.error("--sec-capture and --sec-contact-file must be configured together")

    def collect_sec(root: Path, entries: Sequence[RegistryEntry], urgent: set[str]) -> Sequence[ArchiveRecord]:
        return collect_disclosures(root, args.sec_capture, args.sec_contact_file, entries, urgent=urgent)

    capture = collect_sec if args.sec_capture else None
    try:
        token = _read_collection_token(args.watchlist_token_file)
        scope = _read_collection(args.watchlist_api, token)
        root = args.archive_root.resolve(strict=True)

        def check_collection() -> None:
            if _read_collection(args.watchlist_api, token) != scope:
                raise ValueError("market collection scope changed during capture")

        published = _publish_market(root, scope, check_collection, collect_sec=capture)
    except (OSError, ValueError, RecursionError) as exc:
        parser.exit(2, f"research market publication failed: {exc}\n")
    print(published.model_dump_json())
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
