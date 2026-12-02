import hashlib
import json
from datetime import UTC, datetime, timedelta

import pytest
from service import cli

from tradingbot.snapshots import ArchiveRecord


def record(kind, symbol, at):
    return ArchiveRecord(
        kind=kind,
        provider="fixture",
        record_id=f"{symbol}-{kind}",
        symbol=symbol,
        revision=1,
        event_time=at,
        available_at=at,
        ingested_at=at,
        payload={"source_url": "https://issuer.example/record"},
    )


def issuer_archive(path, records):
    raw = json.dumps({
        "schema_version": "0.1",
        "source_mode": "local_archive",
        "records": [item.model_dump(mode="json") for item in records],
    }).encode()
    path.write_bytes(raw)
    return path, hashlib.sha256(raw).hexdigest()


def test_prepare_research_success(tmp_path, monkeypatch):
    from tradingbot import prepare_research

    known = datetime.now(UTC) - timedelta(minutes=1)
    filings = issuer_archive(tmp_path / "filings.json", [
        record("filing", symbol, known) for symbol in ("NVDA", "TSLA")
    ])
    news = issuer_archive(tmp_path / "news.json", [
        record(kind, symbol, at)
        for kind, symbol, at in (
            ("news", "NVDA", known), ("news", "TSLA", known),
            ("news", "MSFT", known), ("filing", "NVDA", known + timedelta(days=1)),
        )
    ])
    captured = []

    def capture(symbol):
        captured.append(symbol)
        return (record("bar", symbol, datetime.now(UTC)),)

    monkeypatch.setattr(prepare_research, "capture_market", capture)
    output = tmp_path / "prepared"
    result = cli(
        tmp_path, "prepare-research", "--output", output, "--symbols", "NVDA", "TSLA",
        "--source", *filings, "--source", *news,
    )
    assert result.returncode == 0, result.stderr.decode()
    book = json.loads((output / "portfolio.json").read_bytes())
    archive_bytes = (output / "data-archive.json").read_bytes()
    assert json.loads(result.stdout)["archive_sha256"] == hashlib.sha256(archive_bytes).hexdigest()
    archive = json.loads(archive_bytes)
    assert captured == ["NVDA", "TSLA"]
    assert book["cash_usd"] == "1000" and not book["positions"]
    assert archive["source_mode"] == "local_archive"
    assert len(archive["records"]) == 6
    assert {item["symbol"] for item in archive["records"]} == {"NVDA", "TSLA"}
    for item in archive["records"]:
        assert datetime.fromisoformat(item["ingested_at"]) <= datetime.fromisoformat(book["as_of"])


@pytest.mark.parametrize("invalid_digest", [True, False], ids=["invalid_archive_hash", "missing_news"])
def test_prepare_research_err(tmp_path, monkeypatch, invalid_digest):
    from tradingbot import prepare_research

    known = datetime.now(UTC) - timedelta(minutes=1)
    path, digest = issuer_archive(tmp_path / "source.json", [record("filing", "NVDA", known)])
    monkeypatch.setattr(
        prepare_research, "capture_market", lambda symbol: pytest.fail("unexpected market request")
    )
    output = tmp_path / "prepared"
    result = cli(
        tmp_path, "prepare-research", "--output", output, "--symbols", "NVDA",
        "--source", path, "0" * 64 if invalid_digest else digest,
    )
    assert result.returncode == 2
    assert not output.exists()
