from datetime import UTC, datetime, timedelta

from tradingbot import earnings_observations as earnings
from tradingbot.snapshots import ArchiveRecord


def _record(record_id, observed, payload):
    return ArchiveRecord(
        kind="bar", provider="yahoo-finance", record_id=record_id, symbol="NVDA",
        revision=1, event_time=observed, available_at=observed, ingested_at=observed, payload=payload,
    )


def test_earnings_uses_frozen_pre_release_consensus(monkeypatch):
    before = datetime(2026, 12, 7, 18, tzinfo=UTC)
    forecast = _record("completed-daily-technical", before, {
        "earnings_calendar": {
            "dates": ["2026-12-08"], "estimates": {"eps_estimate": "1.20", "revenue_estimate": "1000"},
        },
    })
    pre_trade = _record("market-price", before, {"price_usd": "100"})
    stored = earnings.archive_earnings(forecast, pre_trade, None)
    release = before + timedelta(days=1)
    observation = release + timedelta(minutes=15)
    monkeypatch.setattr(earnings, "_reported_eps", lambda *_: [{
        "release_date": "2026-12-08", "provider_release_time": release.isoformat(),
        "observed_at": observation.isoformat(), "eps_actual": "1.40",
    }])
    stale_calendar = _record("completed-daily-technical", release, {
        "earnings_calendar": {
            "dates": ["2026-12-08"], "estimates": {"eps_estimate": "1.35"},
        },
    })
    post_trade = _record("market-price", observation, {"price_usd": "104"})
    updated = earnings.archive_earnings(stale_calendar, post_trade, stored)
    assert updated.ingested_at == observation
    data = updated.payload["earnings_observations"]
    assert earnings.describe_earnings(data, release, None)["reported_eps"] == []
    context = earnings.describe_earnings(data, observation, post_trade.model_dump(mode="json"))
    assert context["frozen_estimates"][0]["eps_estimate"] == "1.20"
    assert context["reported_eps"][0]["eps_actual_minus_frozen_estimate"] == "0.20"
    assert context["reported_eps"][0]["price_move_since_frozen_reference_pct"] == "4.0000"
    assert "revenue_actual" not in context["reported_eps"][0]
