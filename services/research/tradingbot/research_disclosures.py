"""Refresh issuer-bound SEC disclosures without changing their evidence times."""

import hashlib
import os
import subprocess
from collections import defaultdict
from collections.abc import Sequence
from datetime import UTC, datetime, timedelta
from pathlib import Path
from tempfile import TemporaryDirectory

from tradingbot.security_identity import RegistryEntry
from tradingbot.snapshots import MAX_ARCHIVE_BYTES, ArchiveRecord, _Archive

DISCLOSURE_REFRESH = timedelta(days=1)


class DisclosureCaptureError(ValueError):
    """The SEC collector could not complete its upstream capture."""


def _read_archive(path: Path) -> _Archive:
    with path.open("rb") as source:
        raw = source.read(MAX_ARCHIVE_BYTES + 1)
    if len(raw) > MAX_ARCHIVE_BYTES:
        raise ValueError("SEC archive exceeds the document limit")
    archive = _Archive.model_validate_json(raw)
    if archive.source_mode != "local_archive":
        raise ValueError("SEC publication requires a local archive")
    return archive


def _bind_disclosures(
    records: Sequence[ArchiveRecord], entry: RegistryEntry,
) -> tuple[ArchiveRecord, ...]:
    bound: list[ArchiveRecord] = []
    for record in records:
        if (
            record.symbol != entry.symbol or record.provider != "sec-edgar"
            or record.kind not in {"filing", "news"} or entry.sec_cik is None
            or record.payload.get("cik") != entry.sec_cik
            or record.payload.get("security_id", entry.security_id) != entry.security_id
        ):
            raise ValueError(f"{entry.symbol}: SEC disclosure does not match the pinned issuer")
        if record.kind == "filing" or record.provider in entry.record_providers:
            bound.append(record.model_copy(
                update={"payload": record.payload | {"security_id": entry.security_id}},
            ))
    if not any(record.kind == "filing" for record in bound):
        raise ValueError(f"{entry.symbol}: SEC returned no issuer filing")
    return tuple(bound)


def collect_disclosures(
    root: Path, executable: Path, contact_file: Path, entries: Sequence[RegistryEntry], *, urgent: set[str] | None = None,
) -> list[ArchiveRecord]:
    contact = _read_contact(contact_file)

    cache = root / ".sec-disclosures"
    cache.mkdir(exist_ok=True)
    paths: dict[str, Path] = {}
    due: dict[str, RegistryEntry] = {}
    cached: dict[str, tuple[ArchiveRecord, ...]] = {}
    result: list[ArchiveRecord] = []
    now = datetime.now(UTC)
    for entry in entries:
        if entry.sec_cik is None:
            raise ValueError(f"{entry.symbol}: no SEC CIK in the pinned registry")
        key = hashlib.sha256(f"{entry.symbol}:{entry.sec_cik}".encode("ascii")).hexdigest()
        path = cache / f"{key}.json"
        paths[entry.symbol] = path
        if path.is_file():
            saved = _read_archive(path)
            cached[entry.symbol] = _bind_disclosures(saved.records, entry)
            refresh = timedelta(minutes=45) if urgent and entry.symbol in urgent else DISCLOSURE_REFRESH
            oldest = now - refresh
            if min(r.ingested_at for r in saved.records) >= oldest:
                result.extend(cached[entry.symbol])
                continue
        due[entry.symbol] = entry
    if not due:
        return result

    with TemporaryDirectory(dir=cache) as staging:
        stage = Path(staging)
        draft = stage / "capture.json"
        args = ["--symbols", ",".join(due), "--out", str(draft), "--allow-partial"]
        for entry in due.values():
            args.extend(["--issuer", f"{entry.symbol}={entry.sec_cik}"])
        _capture(executable, contact, args, timeout=150)

        grouped: dict[str, list[ArchiveRecord]] = defaultdict(list)
        for record in _read_archive(draft).records:
            if record.symbol not in due:
                raise ValueError("SEC capture returned an unrequested issuer")
            grouped[record.symbol].append(record)
        for symbol, entry in due.items():
            records = grouped.get(symbol)
            if not records:
                result.extend(cached.get(symbol, ()))
                continue
            result.extend(_bind_disclosures(records, entry))
            stored = _Archive(schema_version="0.1", source_mode="local_archive", records=tuple(records))
            candidate = stage / paths[symbol].name
            candidate.write_text(stored.model_dump_json(), encoding="utf-8")
            candidate.replace(paths[symbol])
    return result


def collect_follow_up_earnings(
    executable: Path, contact_file: Path, entry: RegistryEntry, after: datetime,
) -> tuple[ArchiveRecord, ...]:
    if entry.sec_cik is None:
        raise ValueError(f"{entry.symbol}: no SEC CIK in the pinned registry")
    with TemporaryDirectory() as staging:
        draft = Path(staging) / "earnings.json"
        args = ["--symbols", entry.symbol, "--issuer", f"{entry.symbol}={entry.sec_cik}",
                "--out", str(draft), "--earnings-after", after.isoformat()]
        _capture(executable, _read_contact(contact_file), args, timeout=25)
        records = _read_archive(draft).records
    return _bind_disclosures(records, entry) if records else ()


def _read_contact(contact_file: Path) -> str:
    with contact_file.open("r", encoding="utf-8") as source:
        contact = source.read(513).strip()
    if not contact or len(contact) > 512 or any(char in contact for char in "\r\n\x00"):
        raise ValueError("invalid SEC User-Agent file")
    return contact


def _capture(executable: Path, contact: str, args: Sequence[str], *, timeout: int) -> None:
    try:
        subprocess.run(
            [str(executable.resolve(strict=True)), *args], env=os.environ | {"TRADINGBOT_SEC_USER_AGENT": contact},
            timeout=timeout, stdout=subprocess.DEVNULL, check=True,
        )
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
        raise DisclosureCaptureError("SEC capture failed for " + args[1]) from exc
