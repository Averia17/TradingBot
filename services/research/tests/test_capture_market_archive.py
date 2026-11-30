import hashlib
import json
import sys
from datetime import UTC, datetime, timedelta
from email.message import Message
from io import BytesIO
from pathlib import Path
from types import SimpleNamespace

import pytest

from tradingbot import capture_market_archive
from tradingbot.cli import main
from tradingbot.ingest import main as ingest_main
from tradingbot.prepared_analysis import build_prepared_reports
from tradingbot.security_identity import load_identity_snapshot
from tradingbot.selection import plan_research
from tradingbot.snapshots import load_snapshot

ROOT = Path(__file__).resolve().parents[1]
NOW = datetime(2026, 11, 18, 10, tzinfo=UTC)
URL = "https://market.example/normalized"
PROVIDER = "selection-fixture"
SECURITY = "fixture-current"


def _row(kind, record_id, at, payload):
    return {
        "kind": kind,
        "record_id": record_id,
        "symbol": "TSLA",
        "revision": 1,
        "event_time": at.isoformat(),
        "available_at": at.isoformat(),
        "payload": {"security_id": SECURITY} | payload,
    }


@pytest.fixture
def input_data(tmp_path):
    records = [
        _row(
            "bar",
            f"bar-{index}",
            NOW - timedelta(seconds=age),
            {
                "price_basis": "raw",
                "currency": "USD",
                "volume": 1000,
                "open": "100.00000001",
                "high": "110",
                "low": "99",
                "close": str(close),
            },
        )
        for index, (age, close) in enumerate(((110, 100), (70, 102), (30, 104)))
    ]
    records[-1]["payload"].update(bid="103.99999999", ask="104.00000001")
    listing = _row(
        "listing",
        "listing",
        NOW - timedelta(hours=8),
        {"status": "listed", "effective_at": "2026-11-18T02:00:00Z"},
    )
    records.append(listing)
    config = json.loads((ROOT / "examples/selection/identity-request.json").read_bytes())
    registry = config["identity_registry"]
    registry_path = ROOT / "examples/selection" / registry["ref"]
    (tmp_path / registry["ref"]).write_bytes(registry_path.read_bytes())
    config["candidates"] = [
        candidate for candidate in config["candidates"] if candidate["symbol"] == "TSLA"
    ]
    config.update(analysis_mode="prepared_provider", max_llm_calls=1)
    return {"schema_version": "0.1", "records": records}, config


def _pin(root, name, document):
    raw = json.dumps(document).encode()
    (root / name).write_bytes(raw)
    return {"ref": name, "sha256": hashlib.sha256(raw).hexdigest()}


def _invoke(root, registry, url=URL, manifest=None):
    extra = (
        []
        if manifest is None
        else [
            "--manifest-ref",
            manifest["ref"],
            "--manifest-sha256",
            manifest["sha256"],
        ]
    )
    return main(
        [
            "capture-market",
            "--archive-root",
            str(root),
            "--output",
            "capture",
            "--url",
            url,
            "--provider",
            PROVIDER,
            "--security-id",
            SECURITY,
            "--identity-registry-ref",
            registry["ref"],
            "--identity-registry-sha256",
            registry["sha256"],
            "--max-bar-age-seconds",
            "60",
            *extra,
        ]
    )


def test_capture_publishes_exact_response_and_enables_stable_paper_selection(
    tmp_path, monkeypatch, capsys, input_data
):
    response, config = input_data
    raw = json.dumps(response, indent=2).encode()

    def fetch(url):
        assert url == URL
        return raw, NOW

    monkeypatch.setattr(capture_market_archive, "_fetch", fetch)
    registry = config["identity_registry"]
    assert _invoke(tmp_path, registry) == 0
    result = json.loads(capsys.readouterr().out)
    assert result["captured_at"] == "2026-11-18T10:00:00Z"
    assert result["source_url"] == URL
    source = result["source"]
    assert (tmp_path / source["ref"]).read_bytes() == raw
    assert source["sha256"] == hashlib.sha256(raw).hexdigest()
    manifest_path = tmp_path / "capture/capture-manifest.json"
    monkeypatch.setattr(
        sys, "argv", ["ingest", "--root", str(tmp_path), "--manifest", str(manifest_path)]
    )
    assert ingest_main() == 0
    rebuilt = capsys.readouterr().out.encode()
    archive = (tmp_path / result["data_manifest"]["ref"]).read_bytes()
    assert rebuilt == archive
    assert hashlib.sha256(rebuilt).hexdigest() == result["data_manifest"]["sha256"]
    at_capture = load_snapshot(
        tmp_path, result["data_manifest"], NOW, visibility="locally_ingested"
    )
    before_capture = load_snapshot(
        tmp_path,
        result["data_manifest"],
        NOW - timedelta(microseconds=1),
        visibility="locally_ingested",
    )
    assert not before_capture.records
    assert all(record.ingested_at == NOW for record in at_capture.records)
    assert all(record.payload["source_sha256"] == source["sha256"] for record in at_capture.records)
    assert all("instrument" not in record.payload for record in at_capture.records)
    config["data_manifest"] = result["data_manifest"]
    selected = plan_research(tmp_path, config, trusted_identity_registry=registry)
    assert selected["job"]["security_bindings"] == [{"symbol": "TSLA", "security_id": SECURITY}]
    assert selected["job"]["analysis_mode"] == "prepared_provider"
    assert _invoke(tmp_path, registry) == 2
    assert (tmp_path / source["ref"]).read_bytes() == raw


def test_capture_combines_verified_issuer_history_for_prepared_worker(
    tmp_path, monkeypatch, capsys, input_data
):
    response, config = input_data
    registry = json.loads((tmp_path / config["identity_registry"]["ref"]).read_bytes())
    next(entry for entry in registry["entries"] if entry["security_id"] == SECURITY)["sec_cik"] = (
        "0001318605"
    )
    registry_pin = _pin(tmp_path, "pinned-registry.json", registry)
    config["identity_registry"] = registry_pin
    filing_at = NOW - timedelta(minutes=10)
    filing_source = _pin(
        tmp_path,
        "sec-response.json",
        {
            "cik": "0001318605",
            "filings": {
                "recent": {
                    "accessionNumber": ["0001318605-26-000001"],
                    "acceptanceDateTime": [filing_at.isoformat()],
                    "form": ["8-K"],
                    "reportDate": ["2026-11-18"],
                }
            },
        },
    )
    filing_received = filing_at + timedelta(seconds=1)
    manifest = _pin(
        tmp_path,
        "base-manifest.json",
        {
            "schema_version": "0.1",
            "source_mode": "local_archive",
            "captures": [
                {
                    "kind": "sec_submissions",
                    "source": filing_source,
                    "captured_at": filing_received.isoformat(),
                    "cik": "0001318605",
                    "symbol": "TSLA",
                    "accessions": ["0001318605-26-000001"],
                }
            ],
        },
    )
    response["records"].append(_row("news", "issuer-news", filing_at, {"headline": "Update"}))
    monkeypatch.setattr(
        capture_market_archive, "_fetch", lambda _: (json.dumps(response).encode(), NOW)
    )
    assert _invoke(tmp_path, registry_pin, manifest=manifest) == 0
    config["data_manifest"] = json.loads(capsys.readouterr().out)["data_manifest"]
    job = plan_research(tmp_path, config, trusted_identity_registry=registry_pin)["job"]
    snapshot = load_identity_snapshot(
        tmp_path, job["data_manifest"], registry_pin, NOW, job["security_bindings"]
    )
    reports = build_prepared_reports(snapshot, job["requested_symbols"])["TSLA"]
    assert set(reports) == {"market_report", "fundamentals_report", "news_report"}
    filing = next(record for record in snapshot.records if record.kind == "filing")
    assert filing.ingested_at == filing_received
    assert filing.payload["source_sha256"] == filing_source["sha256"]


@pytest.mark.parametrize("mutation", ["unordered", "future", "missing-bid", "wrong-id", "stale"])
def test_capture_fails_closed_before_publishing(tmp_path, monkeypatch, input_data, mutation):
    response, config = input_data
    records = response["records"]
    if mutation == "unordered":
        records[0], records[2] = records[2], records[0]
    elif mutation == "future":
        records[2]["available_at"] = (NOW + timedelta(seconds=1)).isoformat()
    elif mutation == "missing-bid":
        records[2]["payload"].pop("bid")
        records[2]["payload"].pop("ask")
    elif mutation == "wrong-id":
        records[2]["payload"]["security_id"] = "some-other-issuer"
    else:
        for index, row in enumerate(records[:3]):
            at = (NOW - timedelta(seconds=200 - index * 30)).isoformat()
            row.update(event_time=at, available_at=at)

    monkeypatch.setattr(
        capture_market_archive, "_fetch", lambda _: (json.dumps(response).encode(), NOW)
    )
    assert _invoke(tmp_path, config["identity_registry"]) == 2
    assert not (tmp_path / "capture").exists()


@pytest.mark.parametrize(
    "url",
    [
        "http://market.example/normalized",
        "https://name@market.example/",
        "https://market.example/?token=secret",
    ],
)
def test_capture_rejects_unscoped_or_credential_urls_before_network(tmp_path, input_data, url):
    _, config = input_data
    assert _invoke(tmp_path, config["identity_registry"], url=url) == 2
    assert not (tmp_path / "capture").exists()


def test_capture_interrupted_while_staging_does_not_publish_and_can_retry(
    tmp_path, monkeypatch, input_data
):
    response, config = input_data
    monkeypatch.setattr(
        capture_market_archive, "_fetch", lambda _: (json.dumps(response).encode(), NOW)
    )
    write_bytes = Path.write_bytes

    def interrupt_archive_write(path, data):
        if path.name == "data-archive.json":
            raise OSError("simulated write failure")
        return write_bytes(path, data)

    with monkeypatch.context() as staging:
        staging.setattr(Path, "write_bytes", interrupt_archive_write)
        assert _invoke(tmp_path, config["identity_registry"]) == 2
    assert set(tmp_path.iterdir()) == {tmp_path / config["identity_registry"]["ref"]}
    assert _invoke(tmp_path, config["identity_registry"]) == 0
    assert (tmp_path / "capture/receipt.json").is_file()


def test_https_request_timestamps_after_reading_body_and_disables_redirection(monkeypatch):
    url = "https://localhost:7443/market"
    response = BytesIO(b"{}")
    response.status = 200
    response.headers = Message()
    response.headers["Content-Type"] = "application/json; charset=utf-8"

    class Clock:
        @staticmethod
        def now(tz):
            assert tz == UTC
            assert response.tell() == 2
            return NOW

    def open_response(request, *, timeout):
        assert request.full_url == url
        assert request.method == "GET"
        assert request.get_header("Accept") == "application/json"
        assert timeout > 0
        return response

    def opener(proxy_handler, redirect_handler):
        assert not proxy_handler.proxies
        assert redirect_handler.redirect_request(None, None, 301, None, None, URL) is None
        return SimpleNamespace(open=open_response)

    monkeypatch.setattr(capture_market_archive, "datetime", Clock)
    monkeypatch.setattr(capture_market_archive, "build_opener", opener)
    capture_market_archive._validate_url(url)
    assert capture_market_archive._fetch(url) == (b"{}", NOW)
    assert response.closed
