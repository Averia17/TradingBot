"""Capture Yahoo prices and completed-session indicators through pinned libraries."""

from collections.abc import Mapping
from datetime import UTC, date, datetime, timedelta
from decimal import ROUND_HALF_UP, Decimal, InvalidOperation
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

import pandas as pd
import yfinance as yf
from pydantic import TypeAdapter
from stockstats import StockDataFrame

from tradingbot.contracts import Symbol
from tradingbot.earnings_observations import earnings_decimal
from tradingbot.snapshots import ArchiveRecord

_SYMBOL = TypeAdapter(Symbol)
_OHLCV = ("Open", "High", "Low", "Close", "Volume")
_MINUTE = timedelta(minutes=1)
_SESSION_PRICE_MAX_AGE = timedelta(minutes=30)
ADJUSTED_CLOSE_SESSIONS = 126
BENCHMARK_SYMBOL = "SPY"
BENCHMARK_RECORD = "market-benchmark-spy"
_INDICATORS = {
    "sma20": ("close_20_sma", 20),
    "sma50": ("close_50_sma", 50),
    "sma200": ("close_200_sma", 200),
    "rsi14": ("rsi_14", 15),
    "macd": ("macd", 26),
    "macd_signal": ("macds", 35),
    "atr14": ("atr_14", 15),
}


def _timestamp(value) -> datetime:
    if value is None or isinstance(value, bool):
        raise ValueError("market timestamp is unavailable")
    stamp = (
        pd.Timestamp(value, unit="s", tz="UTC")
        if isinstance(value, int | float)
        else pd.Timestamp(value)
    )
    if pd.isna(stamp) or stamp.tzinfo is None:
        raise ValueError("market timestamp requires a timezone")
    return stamp.to_pydatetime().astimezone(UTC)


def _decimal(value, places: int = 2) -> str:
    try:
        amount = Decimal(str(value))
        if not amount.is_finite():
            raise ValueError("market value is not finite")
        return format(amount.quantize(Decimal(1).scaleb(-places), rounding=ROUND_HALF_UP), "f")
    except InvalidOperation as exc:
        raise ValueError("market value is unavailable") from exc


def _adjusted_close_history(daily: pd.DataFrame) -> list[list[str]]:
    if "Adj Close" not in daily:
        return []
    adjusted = daily["Adj Close"].tail(ADJUSTED_CLOSE_SESSIONS)
    try:
        closes = [_decimal(value, 8) for value in adjusted]
    except ValueError:
        return []
    dates = [stamp.date().isoformat() for stamp in adjusted.index]
    if len(set(dates)) != len(dates) or any(Decimal(close) <= 0 for close in closes):
        return []
    return [[day, close] for day, close in zip(dates, closes, strict=True)]


def _earnings_calendar(snapshot, session_date: date, yahoo_symbol: str) -> dict:
    raw = snapshot.get("Earnings Date") if isinstance(snapshot, Mapping) else None
    days = sorted({item for item in raw if type(item) is date}) if isinstance(raw, (tuple, list)) else []
    dates = [day.isoformat() for day in days if day >= session_date]
    result = {
        "status": "provider_estimate" if 1 <= len(dates) <= 2 else "unavailable",
        "dates": dates if 1 <= len(dates) <= 2 else [],
        "source_url": f"https://finance.yahoo.com/calendar/earnings?symbol={yahoo_symbol}",
    }
    if len(dates) == 1:
        fields = {"eps_estimate": "Earnings Average", "revenue_estimate": "Revenue Average"}
        estimates = {
            field: value for field, column in fields.items()
            if (value := earnings_decimal(snapshot.get(column))) is not None
        }
        if estimates:
            result["estimates"] = estimates
    return result


def _session_at(periods: dict, at: datetime) -> str:
    return next((name for name, (start, end) in periods.items() if start <= at < end),
                "closed" if periods else "unknown")


def _extended_hours_minute(ticker, symbol: str, session: str, bounds: tuple[datetime, datetime]) -> dict | None:
    try:
        minutes = ticker.history(
            period="1d", interval="1m", auto_adjust=False, actions=False, prepost=True, timeout=5,
        )
        metadata = ticker.get_history_metadata()
        if metadata.get("symbol") != symbol or metadata.get("currency") != "USD":
            return None
        if "Close" not in minutes or not isinstance(minutes.index, pd.DatetimeIndex) or minutes.index.has_duplicates:
            return None
        cutoff = datetime.now(UTC)
        start, end = bounds
        for stamp, value in minutes["Close"].sort_index(ascending=False).items():
            opened = _timestamp(stamp)
            observed = opened + _MINUTE
            if opened < start or observed > min(end, cutoff) or cutoff - observed > _SESSION_PRICE_MAX_AGE:
                continue
            price = _decimal(value)
            if Decimal(price) > 0:
                return {"session": session, "price_usd": price, "observed_at": observed.isoformat()}
    except Exception:
        # A failed optional minute feed leaves the regular reference and daily indicators usable.
        return None
    return None


def current_equity_price(record: ArchiveRecord, as_of: datetime) -> dict:
    """Resolve the observed price against the active equity session at the research cutoff."""
    payload = record.payload
    unavailable = {"session": "unknown", "status": "unavailable"}
    try:
        periods = {name: (_timestamp(bounds[0]), _timestamp(bounds[1]))
                   for name, bounds in payload.get("session_bounds", {}).items()}
        session = _session_at(periods, as_of)
        if session == "closed" and as_of - record.available_at > _SESSION_PRICE_MAX_AGE:
            session = "unknown"
        unavailable["session"] = session
        if session not in {"pre", "regular", "post"} or payload.get("currency") != "USD":
            return unavailable
        start, end = periods[session]
        if session == "regular":
            observed = record.event_time
            price = payload["price_usd"]
            basis = "regular_market_last_trade"
            in_session = start <= observed < end
        else:
            minute = payload["extended_hours_minute"]
            if minute["session"] != session:
                return unavailable
            observed = _timestamp(minute["observed_at"])
            price = minute["price_usd"]
            basis = "completed_minute_close"
            in_session = start <= observed - _MINUTE and observed <= end
        if (
            in_session and as_of - _SESSION_PRICE_MAX_AGE <= observed <= record.available_at <= as_of
            and isinstance(price, str) and Decimal(price).is_finite() and Decimal(price) > 0
        ):
            return {"session": session, "status": "available", "currency": "USD",
                    "price_usd": price, "observed_at": observed.isoformat(), "basis": basis}
    except (AttributeError, IndexError, KeyError, TypeError, ValueError, InvalidOperation):
        pass
    return unavailable


def capture_market(
    symbol: str, *, include_calendar: bool = True, include_extended: bool = True,
) -> tuple[ArchiveRecord, ArchiveRecord]:
    """Return regular trade evidence, optional extended-hours prices and completed daily indicators."""
    symbol = _SYMBOL.validate_python(symbol)
    yahoo_symbol = "BRK-B" if symbol == "BRK.B" else symbol
    ticker = yf.Ticker(yahoo_symbol)
    history = ticker.history(
        period="2y", interval="1d", auto_adjust=False, actions=False, prepost=False, timeout=15
    )
    metadata = ticker.get_history_metadata()
    calendar = None
    if include_calendar:
        try:
            calendar = ticker.get_calendar()
        except Exception:
            # A calendar outage leaves the already-observed market prices usable.
            pass
    cutoff = datetime.now(UTC)
    if (
        not isinstance(metadata, Mapping)
        or metadata.get("symbol") != yahoo_symbol
        or metadata.get("currency") != "USD"
    ):
        raise ValueError("Yahoo metadata does not identify the requested USD security")
    try:
        timezone = ZoneInfo(metadata["exchangeTimezoneName"])
    except (KeyError, TypeError, ZoneInfoNotFoundError) as exc:
        raise ValueError("Yahoo exchange timezone is unavailable") from exc
    observed = _timestamp(metadata.get("regularMarketTime"))
    price = _decimal(metadata.get("regularMarketPrice"))
    if observed > cutoff or Decimal(price) <= 0:
        raise ValueError("Yahoo regular trade is future-dated or nonpositive")

    periods = {}
    for name, period in (metadata.get("currentTradingPeriod") or {}).items():
        if name in {"pre", "regular", "post"}:
            start, end = _timestamp(period["start"]), _timestamp(period["end"])
            if start >= end:
                raise ValueError("Yahoo session bounds are not ordered")
            periods[name] = (start, end)
    session = _session_at(periods, cutoff)
    extended = None
    if include_extended and session in {"pre", "post"}:
        extended = _extended_hours_minute(ticker, yahoo_symbol, session, periods[session])
        cutoff = datetime.now(UTC)
        session = _session_at(periods, cutoff)

    if (
        not isinstance(history, pd.DataFrame)
        or history.empty
        or not set(_OHLCV).issubset(history.columns)
    ):
        raise ValueError("Yahoo daily OHLCV is unavailable")
    if (
        not isinstance(history.index, pd.DatetimeIndex)
        or history.index.has_duplicates
        or history.index.hasnans
    ):
        raise ValueError("Yahoo daily OHLCV has ambiguous dates")
    columns = [*_OHLCV, "Adj Close"] if "Adj Close" in history else list(_OHLCV)
    daily = history.loc[:, columns].copy().sort_index()
    daily.index = (
        daily.index.tz_localize(timezone)
        if daily.index.tz is None
        else daily.index.tz_convert(timezone)
    )
    today = cutoff.astimezone(timezone).date()
    regular = periods.get("regular")
    today_closed = (
        regular is not None
        and regular[0].astimezone(timezone).date() == today
        and cutoff >= regular[1]
    )
    daily = daily[(daily.index.date < today) | ((daily.index.date == today) & today_closed)]
    if daily.empty:
        raise ValueError("Yahoo history contains no completed daily session")
    invalid_ranges = []
    for index, row in enumerate(daily.loc[:, list(_OHLCV)].itertuples(index=False, name=None)):
        values = [Decimal(str(value)) for value in row]
        if (
            any(not value.is_finite() for value in values)
            or any(value <= 0 for value in values[:4])
            or values[4] < 0
            or values[4] != values[4].to_integral_value()
        ):
            raise ValueError("Yahoo completed daily OHLCV contains invalid values")
        opening, high, low, close, _ = values
        if high < max(opening, close, low) or low > min(opening, close, high):
            invalid_ranges.append(index)

    skipped_session = None
    if invalid_ranges:
        if len(invalid_ranges) != 1 or len(daily) == 1:
            raise ValueError("Yahoo completed daily price range is inconsistent")
        invalid = invalid_ranges[0]
        skipped_session = daily.index[invalid].date().isoformat()
        # Keep a contiguous indicator window and never use the invalid candle.
        daily = daily.iloc[:invalid] if invalid == len(daily) - 1 else daily.iloc[invalid + 1:]

    statistics = StockDataFrame.retype(daily.loc[:, list(_OHLCV)].copy())
    indicators = {}
    for name, (column, warmup) in _INDICATORS.items():
        if len(daily) >= warmup:
            try:
                indicators[name] = _decimal(statistics[column].iloc[-1], 4)
            except (KeyError, ValueError, ZeroDivisionError):
                continue
    latest = daily.iloc[-1]
    adjusted_closes = _adjusted_close_history(daily)
    shared = {
        "currency": "USD",
        "source_url": f"https://finance.yahoo.com/quote/{yahoo_symbol}/history/",
        "captured_at": cutoff.isoformat(),
    }
    trade = ArchiveRecord(
        kind="bar",
        provider="yahoo-finance",
        record_id="market-price",
        symbol=symbol,
        revision=1,
        event_time=observed,
        available_at=cutoff,
        ingested_at=cutoff,
        payload=shared
        | {
            "price_usd": price,
            "quote_type": "regular_market_last_trade",
            "session": session,
            "session_bounds": {name: [start.isoformat(), end.isoformat()] for name, (start, end) in periods.items()},
        }
        | ({"extended_hours_minute": extended} if extended is not None else {}),
    )
    technical = ArchiveRecord(
        kind="bar",
        provider="yahoo-finance",
        record_id="completed-daily-technical",
        symbol=symbol,
        revision=1,
        event_time=daily.index[-1].to_pydatetime().astimezone(UTC),
        available_at=cutoff,
        ingested_at=cutoff,
        payload=shared
        | {
            "session_date": daily.index[-1].date().isoformat(),
            "row_count": len(daily),
            "event_time_basis": "daily_bar_label",
            "price_basis": "raw",
            "open": _decimal(latest["Open"]),
            "high": _decimal(latest["High"]),
            "low": _decimal(latest["Low"]),
            "close": _decimal(latest["Close"]),
            "volume": int(latest["Volume"]),
            "indicators": indicators,
        }
        | ({"yahoo_adjusted_closes": adjusted_closes} if adjusted_closes else {})
        | ({"excluded_daily_session": skipped_session} if skipped_session else {})
        | ({"earnings_calendar": _earnings_calendar(calendar, today, yahoo_symbol)} if include_calendar else {}),
    )
    return trade, technical


def capture_benchmark() -> ArchiveRecord | None:
    try:
        _, technical = capture_market(BENCHMARK_SYMBOL, include_calendar=False, include_extended=False)
    except Exception:
        # A benchmark is context for research and can be unavailable independently of the watchlist.
        return None
    if "yahoo_adjusted_closes" not in technical.payload:
        return None
    fields = ("currency", "source_url", "session_date", "event_time_basis", "yahoo_adjusted_closes")
    return ArchiveRecord(
        kind="macro", provider=technical.provider, record_id=BENCHMARK_RECORD, symbol=None,
        revision=1, event_time=technical.event_time, available_at=technical.available_at,
        ingested_at=technical.ingested_at,
        payload={"benchmark": BENCHMARK_SYMBOL} | {key: technical.payload[key] for key in fields},
    )
