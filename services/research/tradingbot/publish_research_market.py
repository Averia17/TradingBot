"""Refresh Yahoo market observations in a pinned portfolio research archive."""

import argparse
import hashlib
import json
import os
from collections.abc import Sequence
from datetime import UTC, datetime, timedelta
from pathlib import Path
from tempfile import TemporaryDirectory

from tradingbot.market_capture import capture_market
from tradingbot.security_identity import (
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
) -> ArchiveReference:
    """Publish market evidence for a single owner-managed descriptor."""
    bindings = _distinct_bindings(bindings)
    if len(bindings) > 30:
        raise ValueError("market publication accepts at most 30 watchlist securities")
    root = descriptor.parent.resolve(strict=True)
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
    for binding in bindings:
        if (
            _PRICE_PROVIDER
            not in _resolve_entry(registry.entries, binding, cutoff).record_providers
        ):
            raise ValueError(f"{binding.symbol}: Yahoo market data is not approved by the registry")

    replacements: dict[tuple[str, str, str, str], ArchiveRecord] = {}
    trades: list[ArchiveRecord] = []
    for binding in bindings:
        trade, technical = capture_market(binding.symbol)
        trades.append(trade)
        for item in (trade, technical):
            updated = item.model_copy(
                update={
                    "payload": item.payload | {"security_id": binding.security_id},
                }
            )
            replacements[item.key()] = updated

    cutoff = datetime.now(UTC)
    for trade in trades:
        if cutoff - trade.event_time > timedelta(hours=max_age_hours):
            raise ValueError(f"{trade.symbol}: latest regular market price is stale")
    for previous in archive.records:
        replacement = replacements.get(previous.key())
        if replacement is not None and (
            previous.payload.get("security_id") != replacement.payload["security_id"]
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
    records.extend(item.model_dump(mode="json") for item in replacements.values())
    raw = _encode({"schema_version": "0.2", "source_mode": "local_archive", "records": records})
    if len(raw) > MAX_ARCHIVE_BYTES:
        raise ValueError("market archive exceeds the document limit")
    digest = hashlib.sha256(raw).hexdigest()
    pin = ArchiveReference(ref=f"market-{digest}.json", sha256=digest)
    new_settings = settings | {"data_manifest": pin.model_dump(mode="json")}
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
        descriptor_draft = Path(staging) / "descriptor.json"
        _write_synced(descriptor_draft, encoded_settings)
        if _read_descriptor(descriptor) != original:
            raise ValueError("research input descriptor changed during market capture")
        descriptor_draft.replace(descriptor)
    return pin


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--descriptor", type=Path, required=True)
    parser.add_argument(
        "--registry-ref", required=True, help="Registry relative to the descriptor directory"
    )
    parser.add_argument("--registry-sha256", required=True)
    parser.add_argument(
        "--watchlist", required=True, help="Comma-separated SYMBOL=security-id pairs"
    )
    args = parser.parse_args(argv)
    try:
        pin = ArchiveReference(ref=args.registry_ref, sha256=args.registry_sha256)
        bindings = []
        for item in args.watchlist.split(","):
            symbol, security_id = item.strip().split("=", 1)
            bindings.append(SecurityBinding(symbol=symbol, security_id=security_id))
        published = publish_market(args.descriptor, pin, bindings)
    except (OSError, ValueError, RecursionError) as exc:
        parser.exit(2, f"research market publication failed: {exc}\n")
    print(published.model_dump_json())
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
