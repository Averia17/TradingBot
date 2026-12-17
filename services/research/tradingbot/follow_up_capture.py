"""Publish immutable single-symbol evidence for a waiting follow-up."""

import hashlib
import hmac
import os
from datetime import UTC, datetime, timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from tempfile import TemporaryDirectory
from threading import BoundedSemaphore
from typing import Literal
from zoneinfo import ZoneInfo

from tradingbot.intraday_breakout import capture_intraday_breakout
from tradingbot.market_capture import capture_market
from tradingbot.publish_research_market import (
    COMPOSE_WATCHLIST_ORIGIN,
    _encode,
    _read_collection,
    _read_descriptor,
    _write_synced,
)
from tradingbot.research_disclosures import collect_follow_up_earnings
from tradingbot.security_identity import SecurityBinding, _resolve_entry, load_identity_registry
from tradingbot.snapshots import (
    MAX_ARCHIVE_BYTES,
    SHA256,
    ArchiveReference,
    UTCDateTime,
    _Archive,
    decode_pinned_json,
    read_pinned_bytes,
    read_pinned_json,
)


class CaptureRequest(SecurityBinding):
    schema_version: Literal["1.0"]
    source: Literal["session_close", "sec_earnings", "intraday_breakout"]
    after: UTCDateTime
    base_archive_sha256: SHA256


def capture_follow_up(
    root: Path, watchlist_token: str, sec_contact: Path | None, request: CaptureRequest,
) -> ArchiveReference | None:
    now = datetime.now(UTC)
    if not now - timedelta(hours=2) <= request.after < now:
        raise ValueError("capture cutoff is outside the follow-up window")
    collection = _read_collection(COMPOSE_WATCHLIST_ORIGIN, watchlist_token)
    binding = SecurityBinding(symbol=request.symbol, security_id=request.security_id)
    if binding not in collection.securities:
        raise ValueError("capture security is outside the active watchlist")
    registry = load_identity_registry(root, collection.identity_registry)
    entry = _resolve_entry(registry.entries, binding, now)
    descriptor = root / collection.input_ref
    if not descriptor.parent.resolve(strict=True).is_relative_to(root):
        raise ValueError("capture descriptor is outside the archive root")
    settings = decode_pinned_json(_read_descriptor(descriptor))
    if settings.get("research_scope") != {
        "watchlist_revision": collection.watchlist_revision,
        "securities": [item.model_dump(mode="json") for item in collection.securities],
    }:
        raise ValueError("capture archive watchlist is out of date")
    pin = ArchiveReference.model_validate(settings["data_manifest"])
    if pin.sha256 != request.base_archive_sha256:
        raise ValueError("capture base archive changed")
    if request.source == "intraday_breakout":
        if "yahoo-finance" not in entry.record_providers:
            raise ValueError("Yahoo market data is not approved by the registry")
        breakout = capture_intraday_breakout(binding.symbol, entry.security_id, request.after)
        if breakout is None:
            return None
        captured = (breakout,)
    original = _Archive.model_validate(read_pinned_json(root, pin))
    if original.schema_version != "0.2" or original.source_mode != "local_archive":
        raise ValueError("capture requires an identity-bound local archive")

    if request.source == "session_close":
        if "yahoo-finance" not in entry.record_providers:
            raise ValueError("Yahoo market data is not approved by the registry")
        _, close = capture_market(binding.symbol, include_calendar=False, include_extended=False)
        if close.payload["session_date"] < request.after.astimezone(ZoneInfo("America/New_York")).date().isoformat():
            return None
        # Preserve the hourly market trade and earnings calendar for the prompt.
        previous = next((item for item in reversed(original.records) if item.key() == close.key()), None)
        if previous is not None and close.event_time <= previous.event_time:
            return None
        payload = close.payload | {"security_id": entry.security_id}
        if previous is not None and previous.payload.get("security_id") == entry.security_id:
            for key in ("earnings_calendar", "earnings_observations"):
                if key in previous.payload:
                    payload[key] = previous.payload[key]
        captured = (close.model_copy(update={"payload": payload}),)
    elif request.source == "sec_earnings":
        if sec_contact is None:
            raise ValueError("SEC capture is not configured")
        captured = collect_follow_up_earnings(
            Path("/usr/local/bin/research-sec-capture"), sec_contact, entry, request.after,
        )
        if not captured:
            return None
    if _read_collection(COMPOSE_WATCHLIST_ORIGIN, watchlist_token) != collection:
        raise ValueError("watchlist changed during follow-up capture")
    updated = {item.key() for item in captured}
    records = [item for item in original.records if item.key() not in updated]
    raw = _encode(original.model_copy(update={"records": (*records, *captured)}).model_dump(mode="json"))
    if len(raw) > MAX_ARCHIVE_BYTES:
        raise ValueError("capture archive exceeds the document limit")
    digest = hashlib.sha256(raw).hexdigest()
    pin = ArchiveReference(ref=f"market-{digest}.json", sha256=digest)
    with TemporaryDirectory(dir=root) as staging:
        draft = Path(staging) / pin.ref
        _write_synced(draft, raw)
        publish = os.rename if os.name == "nt" else os.link
        try:
            publish(draft, root / pin.ref)
        except FileExistsError:
            read_pinned_bytes(root, pin)
    return pin


def capture_server(
    address: tuple[str, int], root: Path, watchlist_token: str, capture_token: str, sec_contact: Path | None,
) -> ThreadingHTTPServer:
    capture_limit = BoundedSemaphore(1)

    class CaptureServer(ThreadingHTTPServer):
        slots = BoundedSemaphore(8)

        def process_request(self, request, client_address):
            if not self.slots.acquire(blocking=False):
                self.shutdown_request(request)
                return
            try:
                super().process_request(request, client_address)
            except BaseException:
                self.slots.release()
                raise

        def process_request_thread(self, request, client_address):
            try:
                super().process_request_thread(request, client_address)
            finally:
                self.slots.release()

    class CaptureHandler(BaseHTTPRequestHandler):
        def log_message(self, _format, *_args):
            pass

        def setup(self):
            super().setup()
            self.connection.settimeout(4)

        def _authorized(self):
            auth = self.headers.get("Authorization", "").encode("utf-8")
            return hmac.compare_digest(auth, f"Bearer {capture_token}".encode("ascii"))

        def do_GET(self):
            if self.path != "/readyz":
                self.send_error(404)
                return
            if not self._authorized():
                self.send_error(401)
                return
            try:
                _read_collection(COMPOSE_WATCHLIST_ORIGIN, watchlist_token)
            except ValueError:
                self.send_error(503)
                return
            self.send_response(204)
            self.end_headers()

        def do_POST(self):
            if self.path != "/v1/follow-up-evidence":
                self.send_error(404)
                return
            if not self._authorized():
                self.send_error(401)
                return
            try:
                size = int(self.headers.get("Content-Length", "0"))
                if not 0 < size <= 2048 or self.headers.get_content_type() != "application/json":
                    raise ValueError("invalid request envelope")
                request = CaptureRequest.model_validate(decode_pinned_json(self.rfile.read(size)))
            except (OSError, ValueError, RecursionError):
                self.send_error(400)
                return
            if not capture_limit.acquire(blocking=False):
                self.send_error(503)
                return
            try:
                pin = capture_follow_up(root, watchlist_token, sec_contact, request)
            except Exception as exc:
                print(f"Follow-up evidence unavailable ({type(exc).__name__})", flush=True)
                self.send_error(503)
                return
            finally:
                capture_limit.release()
            if pin is None:
                self.send_response(204)
                self.end_headers()
                return
            raw = pin.model_dump_json().encode("ascii")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)

    return CaptureServer(address, CaptureHandler)
