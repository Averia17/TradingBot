import hashlib
import json
from datetime import UTC, datetime, timedelta

import pytest
from service import cli

from tradingbot import publish_research_market as publisher
from tradingbot.security_identity import SecurityBinding, load_identity_snapshot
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
