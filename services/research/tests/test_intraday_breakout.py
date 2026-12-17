from datetime import UTC, datetime, timedelta

import pandas as pd
import pytest
from service import TESTDATA

from tradingbot.intraday_breakout import intraday_breakout

SESSION_OPEN = datetime(2026, 12, 16, 14, 30, tzinfo=UTC)
SESSION_CLOSE = datetime(2026, 12, 16, 21, 0, tzinfo=UTC)
HOLD_AT = datetime(2026, 12, 16, 18, 12, tzinfo=UTC)
BAR_END = datetime(2026, 12, 16, 18, 37, tzinfo=UTC)


@pytest.fixture
def nvda_minutes():
    # Yahoo Finance's regular-session minute history for 16 December 2026.
    return pd.read_csv(TESTDATA / "nvda-2026-12-16-intraday.csv", index_col="minute_start", parse_dates=["minute_start"])


def test_nvda_breakout_waits_for_completed_minute(nvda_minutes):
    def observe(now):
        return intraday_breakout("NVDA", "fixture-nvda", nvda_minutes, SESSION_OPEN, SESSION_CLOSE, HOLD_AT, now)

    minutes = int((BAR_END - HOLD_AT).total_seconds() // 60)
    for i in range(1, minutes):
        assert observe(HOLD_AT + timedelta(minutes=i, seconds=5)) is None
    assert observe(BAR_END - timedelta(seconds=1)) is None
    observed_at = BAR_END + timedelta(seconds=5)
    record = observe(observed_at)
    assert record.event_time == BAR_END
    assert record.ingested_at == observed_at
    assert record.record_id == "intraday-breakout"
    assert record.payload["previous_30m_high_usd"] == "120.65000153"
    assert record.payload["price_usd"] == "120.67099762"


def test_nvda_breakout_rejects_stale_incomplete_or_pre_hold_evidence(nvda_minutes):
    def observe(minutes, after, now):
        return intraday_breakout("NVDA", "fixture-nvda", minutes, SESSION_OPEN, SESSION_CLOSE, after, now)

    assert observe(nvda_minutes, BAR_END, BAR_END + timedelta(seconds=5)) is None
    assert observe(nvda_minutes.drop(nvda_minutes.index[-8]), HOLD_AT, BAR_END + timedelta(seconds=5)) is None
    assert observe(nvda_minutes.iloc[:-3], HOLD_AT, BAR_END + timedelta(minutes=2)) is None
