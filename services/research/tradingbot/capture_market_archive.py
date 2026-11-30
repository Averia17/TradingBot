"""Capture an owner-approved normalized equity feed into the existing PIT archive format."""

import argparse
import hashlib
import json
from collections import defaultdict
from datetime import UTC, datetime, timedelta
from http.client import HTTPException
from itertools import pairwise
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener

from pydantic import TypeAdapter

from tradingbot.ingest import (
    CaptureManifest,
    MarketBar,
    MarketCapture,
    MarketListing,
    MarketResponse,
    build_archive,
)
from tradingbot.security_identity import (
    SecurityBinding,
    SecurityRegistry,
    _resolve_entry,
    load_identity_registry,
)
from tradingbot.snapshots import (
    MAX_ARCHIVE_BYTES,
    ArchiveReference,
    Identifier,
    decode_pinned_json,
    read_pinned_json,
)

_IDENTIFIER = TypeAdapter(Identifier)


class _NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def _validate_url(url: str) -> None:
    parsed = urlsplit(url)
    port = parsed.port
    if (
        parsed.scheme != "https"
        or not parsed.hostname
        or port == 0
        or not url.isascii()
        or any(ord(char) <= 32 or ord(char) == 127 for char in url)
        or any(char in url for char in "@?#\\")
    ):
        raise ValueError("capture requires a literal HTTPS source URL without credentials or query")


def _fetch(url: str) -> tuple[bytes, datetime]:
    request = Request(url, headers={"Accept": "application/json"}, method="GET")
    opener = build_opener(ProxyHandler({}), _NoRedirect())
    try:
        with opener.open(request, timeout=15) as response:
            if response.status != 200 or response.headers.get_content_type() != "application/json":
                raise ValueError("market source did not return a JSON document")
            raw = response.read(MAX_ARCHIVE_BYTES + 1)
            received_at = datetime.now(UTC)
    except HTTPException as exc:
        raise ValueError("market source HTTP response could not be read") from exc
    if len(raw) > MAX_ARCHIVE_BYTES:
        raise ValueError("market source response exceeds the per-document byte limit")
    return raw, received_at


def _validate_records(
    response: MarketResponse,
    registry: SecurityRegistry,
    ids: set[str],
    provider: str,
    received_at: datetime,
    max_age: timedelta,
) -> None:
    expected = {}
    for entry in registry.entries:
        if entry.security_id in ids and entry.active_at(received_at):
            binding = SecurityBinding(symbol=entry.symbol, security_id=entry.security_id)
            expected[entry.security_id] = _resolve_entry(registry.entries, binding, received_at)
    if expected.keys() != ids:
        raise ValueError("requested identities are not active in the pinned registry")
    if any(provider not in entry.record_providers for entry in expected.values()):
        raise ValueError("market source is not approved by the pinned registry")

    bars = defaultdict(list)
    for record in response.records:
        entry = expected.get(record.payload.security_id)
        if entry is None or record.symbol != entry.symbol:
            raise ValueError("market observation is outside the requested identity bindings")
        if not record.event_time <= record.available_at <= received_at:
            raise ValueError("market event and publication must precede local receipt")
        if isinstance(record, MarketListing):
            if provider != registry.universe_provider:
                raise ValueError("listing data requires the configured universe provider")
        elif record.event_time < entry.effective_at:
            raise ValueError("market observation predates the active instrument binding")
        if isinstance(record, MarketBar):
            bars[entry.security_id].append(record)

    for security_id in ids:
        series = bars[security_id]
        if len(series) < 3 or any(a.event_time >= b.event_time for a, b in pairwise(series)):
            raise ValueError("each instrument requires at least three chronological completed bars")
        latest = series[-1]
        if latest.payload.bid is None or latest.payload.ask is None or latest.payload.volume <= 0:
            raise ValueError("latest completed bar requires observed bid, ask and positive volume")
        if received_at - latest.event_time > max_age:
            raise ValueError("latest completed bar is stale at local receipt")


def _pin(ref: str, raw: bytes) -> ArchiveReference:
    return ArchiveReference(ref=ref, sha256=hashlib.sha256(raw).hexdigest())


def _encode(document: dict) -> bytes:
    raw = json.dumps(document, separators=(",", ":"), ensure_ascii=True).encode("utf-8") + b"\n"
    if len(raw) > MAX_ARCHIVE_BYTES:
        raise ValueError("resulting document exceeds the per-document byte limit")
    return raw


def capture_from_args(args: argparse.Namespace) -> dict:
    _validate_url(args.url)
    ids = {_IDENTIFIER.validate_python(item) for item in args.security_id}
    if len(ids) != len(args.security_id) or not 1 <= len(ids) <= 100:
        raise ValueError("capture requires one to 100 distinct security IDs")
    if not 1 <= args.max_bar_age_seconds <= 86400 * 7:
        raise ValueError("bar age must be between one second and seven days")
    provider = _IDENTIFIER.validate_python(args.provider)
    root = args.archive_root.resolve(strict=True)
    registry_pin = ArchiveReference(
        ref=args.identity_registry_ref, sha256=args.identity_registry_sha256
    )
    registry = load_identity_registry(root, registry_pin)
    output = root / ArchiveReference(ref=args.output, sha256="0" * 64).ref
    output.parent.resolve(strict=True).relative_to(root)
    if output.exists():
        raise FileExistsError("capture output already exists; choose a new directory")

    captures = ()
    if args.manifest_ref is not None or args.manifest_sha256 is not None:
        manifest_pin = ArchiveReference(ref=args.manifest_ref, sha256=args.manifest_sha256)
        prior = CaptureManifest.model_validate(read_pinned_json(root, manifest_pin))
        if prior.source_mode != "local_archive":
            raise ValueError("additional observations must use a local archive manifest")
        captures = prior.captures

    raw, received_at = _fetch(args.url)
    response = MarketResponse.model_validate(decode_pinned_json(raw))
    _validate_records(
        response, registry, ids, provider, received_at, timedelta(seconds=args.max_bar_age_seconds)
    )
    prefix = output.relative_to(root).as_posix()
    source = _pin(f"{prefix}/market-response.json", raw)
    capture = MarketCapture(
        kind="normalized_market",
        source=source,
        captured_at=received_at,
        provider=provider,
    )
    manifest = CaptureManifest(
        schema_version="0.1", source_mode="local_archive", captures=(*captures, capture)
    )
    # Build through the normal importer, then publish the whole capture in one rename.
    with TemporaryDirectory(dir=output.parent) as staging:
        # Preserve normal archive directory permissions when the worker runs under another UID.
        stage = Path(staging) / "capture"
        stage.mkdir()
        response_path = stage / "market-response.json"
        response_path.write_bytes(raw)
        staging_pin = source.model_copy(update={"ref": response_path.relative_to(root).as_posix()})
        staging_capture = capture.model_copy(update={"source": staging_pin})
        staging_manifest = manifest.model_copy(update={"captures": (*captures, staging_capture)})
        archive = build_archive(root, staging_manifest.model_dump(mode="json"))
        archive_raw = _encode(archive)
        archive_pin = _pin(f"{prefix}/data-archive.json", archive_raw)
        receipt = {
            "provider": provider,
            "source_url": args.url,
            "captured_at": capture.model_dump(mode="json")["captured_at"],
            "source": source.model_dump(mode="json"),
            "identity_registry": registry_pin.model_dump(mode="json"),
            "data_manifest": archive_pin.model_dump(mode="json"),
        }
        (stage / "capture-manifest.json").write_bytes(_encode(manifest.model_dump(mode="json")))
        (stage / "data-archive.json").write_bytes(archive_raw)
        (stage / "receipt.json").write_bytes(_encode(receipt))
        if output.exists():
            raise FileExistsError("capture output already exists; choose a new directory")
        stage.rename(output)
    return receipt
