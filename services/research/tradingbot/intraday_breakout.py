"""Capture a completed regular-session equity breakout for shadow research."""

from datetime import UTC, datetime, timedelta
from decimal import ROUND_HALF_UP, Decimal

import yfinance as yf

from tradingbot.market_capture import _timestamp
from tradingbot.snapshots import ArchiveRecord


def capture_intraday_breakout(symbol: str, security_id: str, after: datetime) -> ArchiveRecord | None:
    yahoo_symbol = "BRK-B" if symbol == "BRK.B" else symbol
    ticker = yf.Ticker(yahoo_symbol)
    minutes = ticker.history(period="1d", interval="1m", auto_adjust=False, prepost=False, timeout=5)
    metadata = ticker.get_history_metadata()
    now = datetime.now(UTC)
    if metadata.get("symbol") != yahoo_symbol or metadata.get("currency") != "USD":
        raise ValueError("intraday data does not identify the requested USD security")
    session = metadata["currentTradingPeriod"]["regular"]
    return intraday_breakout(symbol, security_id, minutes, _timestamp(session["start"]), _timestamp(session["end"]), after, now)


def intraday_breakout(symbol, security_id, minutes, opens, closes, after, now) -> ArchiveRecord | None:
    minute = timedelta(minutes=1)
    if not opens + 31 * minute <= now < closes:
        return None
    rows = []
    for stamp, high, low, close, volume in minutes[["High", "Low", "Close", "Volume"]].itertuples():
        start = _timestamp(stamp)
        if not opens <= start or start + minute > now:
            continue
        prices = tuple(Decimal(str(value)) for value in (high, low, close))
        volume = Decimal(str(volume))
        if any(not price.is_finite() or price <= 0 for price in prices) or not volume.is_finite() or volume < 0:
            return None
        high, low, close = prices
        if low > close or close > high or start != opens + len(rows) * minute:
            return None
        rows.append((start, high, low, close, volume))
    if len(rows) < 31:
        return None
    start, _, _, close, volume = rows[-1]
    ended = start + minute
    if not max(after, now - 2 * minute) < ended or volume <= 0:
        return None
    # Compare against preceding bars only. The session VWAP estimate uses typical prices.
    previous_high = max(row[1] for row in rows[-31:-1])
    total_volume = sum(row[4] for row in rows)
    weighted_sum = sum((h + low + c) * v for _, h, low, c, v in rows)
    if close <= previous_high or close * 3 * total_volume <= weighted_sum:
        return None
    quantum = Decimal("0.00000001")

    def price(value):
        return format(value.quantize(quantum, rounding=ROUND_HALF_UP), "f")

    return ArchiveRecord(
        symbol=symbol, kind="bar", provider="yahoo-finance", record_id="intraday-breakout", revision=1,
        event_time=ended, available_at=now, ingested_at=now,
        payload={"security_id": security_id, "currency": "USD", "price_usd": price(close),
                 "previous_30m_high_usd": price(previous_high), "vwap_estimate_usd": price(weighted_sum / (3 * total_volume)),
                 "minute_volume": str(volume), "event_time_basis": "completed_minute_end"},
    )
