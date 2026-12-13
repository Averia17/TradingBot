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


def _read_collection(origin: str, token: str) -> MarketCollection:
    endpoint = urlsplit(origin)
    if (
        endpoint.scheme != "http" or endpoint.username is not None
        or endpoint.path not in ("", "/") or endpoint.query or endpoint.fragment
        or not endpoint.hostname
        or (origin not in {COMPOSE_WATCHLIST_ORIGIN, "http://trading-api:8080"} and not _loopback(endpoint.hostname))
    ):
        raise ValueError("watchlist API must use numeric loopback or the Compose Trading API origin")
    connection = HTTPConnection(endpoint.hostname, endpoint.port, timeout=8)
    try:
        connection.request("GET", _COLLECTION_PATH, headers={"Authorization": f"Bearer {token}"})
        with connection.getresponse() as response:
            if response.status != 200 or response.headers.get_content_type() != "application/json":
                raise ValueError(f"watchlist API did not return collection JSON (HTTP {response.status})")
            raw = response.read(_MAX_COLLECTION_BYTES + 1)
    except (HTTPException, OSError) as exc:
        raise ValueError("watchlist API connection failed") from exc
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


def publish_market(
    descriptor: Path,
    registry_pin: ArchiveReference,
    bindings: Sequence[SecurityBinding],
    *,
    archive_root: Path | None = None,
    check_collection: Callable[[], None] | None = None,
    collect_sec: Callable[[Path, Sequence[RegistryEntry], set[str]], Sequence[ArchiveRecord]] | None = None,
    watchlist_revision: int | None = None,
) -> ArchiveReference:
    """Publish market evidence for a single owner-managed descriptor."""
    bindings = _distinct_bindings(bindings)
    if len(bindings) > 30:
        raise ValueError("market publication accepts at most 30 watchlist securities")
    root = archive_root or descriptor.parent.resolve(strict=True)
    original = _read_descriptor(descriptor)
    settings = decode_pinned_json(original)
    if not isinstance(settings, dict) or settings.get("schema_version") != "0.1":
        raise ValueError("unsupported research input descriptor")
    if "research_scope" in settings and watchlist_revision is None:
        raise ValueError("this research input is managed by the Trading API watchlist")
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
        if check_collection is None:
            raise
        # The complete batch must pass the prepared evidence check before it is published.
        print(f"{exc}. Checking previously archived disclosures.", file=sys.stderr)
        disclosures = ()
    cutoff = datetime.now(UTC)
    for trade in trades:
        if cutoff - trade.event_time > timedelta(hours=max_age_hours):
            raise ValueError(f"{trade.symbol}: latest regular market price is stale")
    for previous in archive.records:
        replacement = replacements.get(previous.key())
        if replacement is not None and (
            previous.payload.get("security_id") != replacement.payload.get("security_id")
            or replacement.event_time < previous.event_time
        ):
            raise ValueError(
                f"{previous.symbol}: market replacement changes identity or moves backwards"
            )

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
    new_settings = settings | {"data_manifest": pin.model_dump(mode="json")}
    if watchlist_revision is not None:
        new_settings["research_scope"] = {
            "watchlist_revision": watchlist_revision,
            "securities": [binding.model_dump(mode="json") for binding in bindings],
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
        if not set(replacements) <= {item.key() for item in projected.records}:
            raise ValueError(
                "prepared market observations are unavailable for the pinned watchlist"
            )
        if check_collection is not None:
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
    parser.add_argument("--descriptor", type=Path)
    parser.add_argument(
        "--registry-ref", help="Registry relative to the descriptor directory"
    )
    parser.add_argument("--registry-sha256")
    source = parser.add_mutually_exclusive_group(required=True)
    source.add_argument("--watchlist", help="Explicit comma-separated SYMBOL=security-id pairs")
    source.add_argument("--watchlist-api", help="Trading API loopback or Compose origin for PAPER collection")
    parser.add_argument("--archive-root", type=Path)
    parser.add_argument("--watchlist-token-file", type=Path)
    parser.add_argument("--sec-capture", type=Path)
    parser.add_argument("--sec-contact-file", type=Path)
    args = parser.parse_args(argv)
    if bool(args.sec_capture) != bool(args.sec_contact_file):
        parser.error("--sec-capture and --sec-contact-file must be configured together")

    def collect_sec(root: Path, entries: Sequence[RegistryEntry], urgent: set[str]) -> Sequence[ArchiveRecord]:
        return collect_disclosures(root, args.sec_capture, args.sec_contact_file, entries, urgent=urgent)

    capture = collect_sec if args.sec_capture else None
    try:
        if args.watchlist_api:
            if not args.archive_root or not args.watchlist_token_file or any(
                (args.descriptor, args.registry_ref, args.registry_sha256)
            ):
                parser.error("--watchlist-api requires --archive-root and --watchlist-token-file")
            token = _read_collection_token(args.watchlist_token_file)
            scope = _read_collection(args.watchlist_api, token)
            root = args.archive_root.resolve(strict=True)
            descriptor = root / scope.input_ref
            if not descriptor.parent.resolve(strict=True).is_relative_to(root):
                raise ValueError("market collection descriptor is outside the archive root")

            def check_collection() -> None:
                if _read_collection(args.watchlist_api, token) != scope:
                    raise ValueError("market collection scope changed during capture")

            published = publish_market(
                descriptor, scope.identity_registry, scope.securities,
                archive_root=root, check_collection=check_collection, collect_sec=capture,
                watchlist_revision=scope.watchlist_revision,
            )
        else:
            if not all((args.descriptor, args.registry_ref, args.registry_sha256)) or any(
                (args.archive_root, args.watchlist_token_file)
            ):
                parser.error("--watchlist requires --descriptor, --registry-ref and --registry-sha256")
            pin = ArchiveReference(ref=args.registry_ref, sha256=args.registry_sha256)
            bindings = []
            for item in args.watchlist.split(","):
                symbol, security_id = item.strip().split("=", 1)
                bindings.append(SecurityBinding(symbol=symbol, security_id=security_id))
            published = publish_market(args.descriptor, pin, bindings, collect_sec=capture)
    except (OSError, ValueError, RecursionError) as exc:
        parser.exit(2, f"research market publication failed: {exc}\n")
    print(published.model_dump_json())
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
