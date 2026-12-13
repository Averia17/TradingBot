import hashlib
import json
from datetime import UTC, datetime, timedelta
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread

import pytest
from service import cli

from tradingbot import follow_up_capture, research_disclosures
from tradingbot import publish_research_market as publisher
from tradingbot.security_identity import RegistryEntry, SecurityBinding, load_identity_snapshot
from tradingbot.snapshots import ArchiveRecord, ArchiveReference

NOW = datetime(2026, 12, 1, 21, 0, tzinfo=UTC)
BINDING = SecurityBinding(symbol="NVDA", security_id="xnas-nvda")


def dump(path, content):
    raw = json.dumps(content).encode()
    path.write_bytes(raw)
    return ArchiveReference(ref=path.name, sha256=hashlib.sha256(raw).hexdigest())


def record(kind, provider, record_id, at, payload):
    return ArchiveRecord(
        kind=kind,
        provider=provider,
        record_id=record_id,
        symbol="NVDA",
        revision=1,
        event_time=at,
        available_at=at,
        ingested_at=at,
        payload=payload,
    ).model_dump(mode="json")


@pytest.fixture
def source(tmp_path, monkeypatch):
    class FixedClock(datetime):
        @classmethod
        def now(cls, tz=None):
            return NOW.astimezone(tz)

    monkeypatch.setattr(publisher, "datetime", FixedClock)
    monkeypatch.setattr(publisher, "capture_benchmark", lambda: None)
    older = NOW - timedelta(minutes=45)
    identity = {"security_id": BINDING.security_id}
    listing = record(
        "listing",
        "roster",
        "event",
        older,
        identity
        | {
            "status": "listed",
            "effective_at": older.isoformat(),
            "source_sha256": "1" * 64,
        },
    )
    news = record("news", "issuer", "release", older, identity | {"headline": "Preserve me"})
    filing = record("filing", "issuer", "quarter", older, identity | {"period": "Q3"})
    old_trade = record(
        "bar", "yahoo-finance", "market-price", older, identity | {"price_usd": "150"}
    )
    old_technical = record(
        "bar",
        "yahoo-finance",
        "completed-daily-technical",
        older,
        identity
        | {
            "close": "148",
        },
    )
    unrelated_bar = record("bar", "issuer", "official-close", older, identity | {"close": "140"})
    preserved = [listing, news, filing, unrelated_bar]
    archive = dump(
        tmp_path / "old.json",
        {
            "schema_version": "0.2",
            "source_mode": "local_archive",
            "records": [*preserved, old_trade, old_technical],
        },
    )
    registry = dump(
        tmp_path / "registry.json",
        {
            "schema_version": "0.1",
            "universe_provider": "roster",
            "entries": [
                {
                    "symbol": BINDING.symbol,
                    **identity,
                    "record_providers": ["yahoo-finance", "issuer"],
                    "available_at": older.isoformat(),
                    "effective_at": older.isoformat(),
                }
            ],
        },
    )
    descriptor = tmp_path / "telegram-research-input.json"
    original = {
        "schema_version": "0.1",
        "max_market_age_hours": 1,
        "data_manifest": archive.model_dump(mode="json"),
        "policy": {"policy_version": "owner-v1"},
        "marks": [{"price_usd": "151.00", "at": older.isoformat()}],
    }
    dump(descriptor, original)
    return descriptor, original, registry, archive, preserved


def observations(at):
    return tuple(
        ArchiveRecord.model_validate(record("bar", "yahoo-finance", key, at, payload))
        for key, payload in [
            ("market-price", {"price_usd": "155.50"}),
            ("completed-daily-technical", {"close": "152.00"}),
        ]
    )


def publish(path, registry):
    return cli(
        path.parent, "--descriptor", path, "--registry-ref", registry.ref,
        "--registry-sha256", registry.sha256, "--watchlist", "NVDA=xnas-nvda",
        entrypoint=publisher.main,
    )


def test_publish_success(source, monkeypatch):
    path, original, registry, archive, preserved = source
    at = NOW - timedelta(seconds=15)
    monkeypatch.setattr(publisher, "capture_market", lambda symbol: observations(at))

    result = publish(path, registry)
    assert result.returncode == 0, result.stderr.decode()
    pin = ArchiveReference.model_validate_json(result.stdout)

    assert pin.ref == f"market-{pin.sha256}.json"
    assert json.loads(path.read_bytes()) == original | {
        "data_manifest": pin.model_dump(mode="json")
    }
    assert hashlib.sha256((path.parent / archive.ref).read_bytes()).hexdigest() == archive.sha256
    snapshot = load_identity_snapshot(path.parent, pin, registry, NOW, (BINDING,))
    raw = json.loads((path.parent / pin.ref).read_bytes())
    assert raw["records"][: len(preserved)] == preserved
    assert len(snapshot.records) == len(preserved) + 2
    assert (
        next(item.event_time for item in snapshot.records if item.record_id == "market-price") == at
    )
    assert publish(path, registry).stdout == result.stdout


@pytest.mark.parametrize("trigger", ["session_close", "sec_earnings"])
def test_follow_up_capture_publishes_only_requested_evidence(source, monkeypatch, trigger):
    path, original, registry, archive, _ = source
    original["research_scope"] = {"watchlist_revision": 1, "securities": [BINDING.model_dump(mode="json")]}
    dump(path, original)
    collection = publisher.MarketCollection(
        schema_version="1.0", watchlist_revision=1, account_version=1,
        input_ref=path.name, identity_registry=registry, securities=(BINDING,),
    )
    monkeypatch.setattr(follow_up_capture, "datetime", publisher.datetime)
    monkeypatch.setattr(follow_up_capture, "_read_collection", lambda *_: collection)
    requested = []

    def yahoo(symbol, *, include_calendar):
        requested.append(("yahoo", symbol))
        assert not include_calendar
        trade, close = observations(NOW)
        return trade, close.model_copy(update={"payload": close.payload | {"session_date": "2026-12-01"}})

    def sec(_executable, _contact, entry, _after):
        requested.append(("sec", entry.symbol))
        return (ArchiveRecord.model_validate(record(
            "filing", "sec-edgar", "new-earnings", NOW,
            {"security_id": entry.security_id, "cik": "0001045810", "form": "8-K", "items": "2.02"},
        )),)

    monkeypatch.setattr(follow_up_capture, "capture_market", yahoo)
    monkeypatch.setattr(follow_up_capture, "collect_follow_up_earnings", sec)
    server = follow_up_capture.capture_server(("127.0.0.1", 0), path.parent, "a" * 64, "b" * 64, path)
    thread = Thread(target=server.serve_forever)
    thread.start()
    body = follow_up_capture.CaptureRequest(
        schema_version="1.0", source=trigger, after=NOW - timedelta(minutes=10),
        symbol=BINDING.symbol, security_id=BINDING.security_id, base_archive_sha256=archive.sha256,
    ).model_dump_json()
    connection = HTTPConnection(*server.server_address, timeout=5)
    try:
        for token, status in (("a" * 64, 401), ("b" * 64, 200)):
            connection.request("POST", "/v1/follow-up-evidence", body, {
                "Authorization": "Bearer " + token, "Content-Type": "application/json",
            })
            with connection.getresponse() as response:
                assert response.status == status
                raw = response.read()
    finally:
        connection.close()
        server.shutdown()
        server.server_close()
        thread.join()
    pin = ArchiveReference.model_validate_json(raw)
    evidence = json.loads((path.parent / pin.ref).read_bytes())["records"]
    expected = "completed-daily-technical" if trigger == "session_close" else "new-earnings"
    assert [row["symbol"] for row in evidence if row["record_id"] == expected] == [BINDING.symbol]
    assert requested == [("yahoo" if trigger == "session_close" else "sec", BINDING.symbol)]
    assert json.loads(path.read_bytes()) == original
    assert hashlib.sha256((path.parent / archive.ref).read_bytes()).hexdigest() == archive.sha256


def test_publish_pins_one_benchmark_without_adding_a_watchlist_security(source, monkeypatch):
    path, _, registry, _, _ = source
    at = NOW - timedelta(seconds=15)
    monkeypatch.setattr(publisher, "capture_market", lambda symbol: observations(at))
    benchmark = ArchiveRecord(
        kind="macro", symbol=None, record_id="market-benchmark-spy", provider="yahoo-finance",
        revision=1, event_time=at, available_at=at, ingested_at=at,
        payload={"benchmark": "SPY", "currency": "USD", "event_time_basis": "daily_bar_label"},
    )
    monkeypatch.setattr(publisher, "capture_benchmark", lambda: benchmark)
    result = publish(path, registry)
    assert result.returncode == 0, result.stderr.decode()
    snapshot = load_identity_snapshot(
        path.parent, ArchiveReference.model_validate_json(result.stdout), registry, NOW, (BINDING,),
    )
    assert snapshot.symbols == ("NVDA",)
    assert [row for row in snapshot.records if row.symbol is None] == [benchmark]
    assert publish(path, registry).stdout == result.stdout


def test_publish_merges_disclosures_without_retimestamping_replay(source, monkeypatch):
    path, _, registry, _, _ = source
    raw_registry = json.loads((path.parent / registry.ref).read_bytes())
    raw_registry["entries"][0]["sec_cik"] = "0001045810"
    raw_registry["entries"][0]["record_providers"].append("sec-edgar")
    registry = dump(path.parent / registry.ref, raw_registry)
    monkeypatch.setattr(publisher, "capture_market", lambda symbol: observations(NOW))
    issuer = {"security_id": BINDING.security_id, "cik": "0001045810"}
    published_at = NOW - timedelta(days=30)
    filing = ArchiveRecord.model_validate(record("filing", "sec-edgar", "sec-quarter", published_at, issuer))
    news = ArchiveRecord.model_validate(record("news", "sec-edgar", "sec-event", published_at, issuer))

    def disclosures(root, entries, urgent):
        assert not urgent
        assert root == path.parent and [entry.sec_cik for entry in entries] == ["0001045810"]
        return (filing, news)

    first = publisher.publish_market(path, registry, [BINDING], collect_sec=disclosures)
    second = publisher.publish_market(path, registry, [BINDING], collect_sec=disclosures)
    assert first == second
    snapshot = load_identity_snapshot(path.parent, first, registry, NOW, [BINDING])
    assert filing in snapshot.records and news in snapshot.records


@pytest.mark.parametrize("with_filing", [False, True])
def test_publish_checks_full_evidence_when_sec_capture_fails(source, monkeypatch, with_filing):
    path, original, registry, archive, _ = source
    if not with_filing:
        raw = json.loads((path.parent / archive.ref).read_bytes())
        raw["records"] = [row for row in raw["records"] if row["kind"] != "filing"]
        original["data_manifest"] = dump(path.parent / archive.ref, raw).model_dump(mode="json")
        dump(path, original)
    monkeypatch.setattr(publisher, "capture_market", lambda symbol: observations(NOW))

    def unavailable(_root, _entries, _urgent):
        raise research_disclosures.DisclosureCaptureError("SEC capture failed")

    def publish_current():
        return publisher.publish_market(
            path, registry, [BINDING], collect_sec=unavailable, check_collection=lambda: None,
            watchlist_revision=1,
        )

    if with_filing:
        current = publish_current()
        snapshot = load_identity_snapshot(path.parent, current, registry, NOW, [BINDING])
        assert [row.event_time for row in snapshot.records if row.kind == "filing"] == [
            NOW - timedelta(minutes=45)
        ]
    else:
        with pytest.raises(ValueError, match="NVDA: prepared data is missing an available filing"):
            publish_current()
        assert json.loads(path.read_bytes()) == original


def test_sec_refresh_reuses_same_issuer_and_collects_new_subscriptions(tmp_path, monkeypatch):
    executable = tmp_path / "capture"
    executable.touch()
    contact = tmp_path / "sec-contact.txt"
    contact.write_text("Test collector admin@example.test", encoding="ascii")
    now = datetime.now(UTC)
    entries = [
        RegistryEntry(
            symbol=symbol, security_id=f"issuer-{symbol}", sec_cik=cik,
            record_providers=("sec-edgar",), available_at=now, effective_at=now,
        )
        for symbol, cik in (("NVDA", "0001045810"), ("AMZN", "0001018724"))
    ]
    requests = []

    def run(args, **_kwargs):
        selected = args[args.index("--symbols") + 1].split(",")
        requests.append(selected)
        path = tmp_path / args[args.index("--out") + 1]
        records = [
            record(
                "filing", "sec-edgar", "quarter", now, {"cik": entry.sec_cik},
            ) | {"symbol": entry.symbol}
            for entry in entries if entry.symbol in selected
        ]
        dump(path, {"schema_version": "0.1", "source_mode": "local_archive", "records": records})

    monkeypatch.setattr(research_disclosures.subprocess, "run", run)
    first = research_disclosures.collect_disclosures(tmp_path, executable, contact, entries[:1])
    expanded = research_disclosures.collect_disclosures(tmp_path, executable, contact, entries)
    replay = research_disclosures.collect_disclosures(tmp_path, executable, contact, entries)
    assert requests == [["NVDA"], ["AMZN"]]
    assert expanded == replay and first == expanded[:1]
    assert {item.payload["security_id"] for item in expanded} == {"issuer-NVDA", "issuer-AMZN"}


def test_manual_publish_cannot_replace_the_trading_api_watchlist(source):
    path, original, registry, _, _ = source
    active = original | {"research_scope": {
        "watchlist_revision": 1, "securities": [BINDING.model_dump(mode="json")],
    }}
    dump(path, active)

    result = publish(path, registry)
    assert result.returncode == 2
    assert b"managed by the Trading API watchlist" in result.stderr
    assert json.loads(path.read_bytes()) == active


def test_publish_stale_capture_err(source, monkeypatch):
    path, _, registry, _, _ = source
    raw = path.read_bytes()
    monkeypatch.setattr(
        publisher, "capture_market", lambda symbol: observations(NOW - timedelta(hours=2))
    )

    result = publish(path, registry)
    assert result.returncode == 2
    assert b"market price is stale" in result.stderr

    assert path.read_bytes() == raw
    assert not list(path.parent.glob("market-*.json"))


def test_publish_descriptor_changed_err(source, monkeypatch):
    path, original, registry, _, _ = source
    edited = original | {"max_market_age_hours": 2}

    def capture(symbol):
        dump(path, edited)
        return observations(NOW - timedelta(seconds=15))

    monkeypatch.setattr(publisher, "capture_market", capture)

    result = publish(path, registry)
    assert result.returncode == 2
    assert b"descriptor changed" in result.stderr

    assert json.loads(path.read_bytes()) == edited


@pytest.mark.parametrize("changed", [False, True])
@pytest.mark.parametrize("compose", [False, True])
def test_publish_uses_trading_api_collection(source, monkeypatch, changed, compose):
    path, original, registry, _, _ = source
    requested = []
    reads = []
    token = path.with_name("token.txt")
    token.write_text("a" * 64, encoding="ascii")

    class CollectionEndpoint(BaseHTTPRequestHandler):
        def do_GET(self):
            reads.append((self.path, self.headers.get("Authorization")))
            raw = json.dumps({
                "schema_version": "1.0", "account_version": 1,
                "watchlist_revision": len(reads) if changed else 1,
                "input_ref": path.name, "identity_registry": registry.model_dump(mode="json"),
                "securities": [BINDING.model_dump(mode="json")],
            }).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.end_headers()
            self.wfile.write(raw)

    def capture(symbol):
        requested.append(symbol)
        return observations(NOW - timedelta(seconds=15))

    monkeypatch.setattr(publisher, "capture_market", capture)
    with ThreadingHTTPServer(("127.0.0.1", 0), CollectionEndpoint) as server:
        origin = f"http://127.0.0.1:{server.server_port}"
        if compose:
            origin = "http://trading-api:8080"

            def connect(host, port, *, timeout):
                assert (host, port) == ("trading-api", 8080)
                return HTTPConnection("127.0.0.1", server.server_port, timeout=timeout)

            monkeypatch.setattr(publisher, "HTTPConnection", connect)
        worker = Thread(target=server.serve_forever)
        worker.start()
        try:
            result = cli(
                path.parent, "--archive-root", path.parent, "--watchlist-api",
                origin, "--watchlist-token-file", token,
                entrypoint=publisher.main,
            )
        finally:
            server.shutdown()
            worker.join()
    assert requested == ["NVDA"]
    assert reads == [("/v1/research/portfolio-watchlist/collection", "Bearer " + "a" * 64)] * 2
    if changed:
        assert result.returncode == 2
        assert b"collection scope changed" in result.stderr
        assert json.loads(path.read_bytes()) == original
    else:
        assert result.returncode == 0, result.stderr.decode()
        descriptor = json.loads(path.read_bytes())
        assert descriptor["data_manifest"]["sha256"] != original["data_manifest"]["sha256"]
        assert descriptor["research_scope"] == {
            "watchlist_revision": 1,
            "securities": [BINDING.model_dump(mode="json")],
        }
