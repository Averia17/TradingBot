"""Keep observed earnings expectations separate from post-release values."""

from datetime import UTC, date, datetime, timedelta
from decimal import Decimal
from zoneinfo import ZoneInfo

import pandas as pd
import yfinance as yf

from tradingbot.snapshots import ArchiveRecord

_EASTERN = ZoneInfo("America/New_York")


def _items(payload: dict, key: str) -> list:
    value = payload.get(key)
    return value if isinstance(value, list) else []


def earnings_near(technical: ArchiveRecord) -> bool:
    today = technical.ingested_at.astimezone(_EASTERN).date()
    start, end = (today - timedelta(days=2)).isoformat(), (today + timedelta(days=1)).isoformat()
    calendar = technical.payload.get("earnings_calendar")
    archived = technical.payload.get("earnings_observations")
    days = _items(calendar, "dates") if isinstance(calendar, dict) else []
    if isinstance(archived, dict):
        days = days + [row.get("release_date") for row in _items(archived, "forecasts") if isinstance(row, dict)]
    return any(isinstance(day, str) and start <= day <= end for day in days)


def earnings_decimal(value: object) -> str | None:
    if isinstance(value, bool):
        return None
    try:
        amount = Decimal(str(value))
    except ArithmeticError:
        return None
    if not amount.is_finite() or not -10**15 <= amount <= 10**15 or abs(amount.as_tuple().exponent) > 16:
        return None
    return format(amount, "f")


def _reported_eps(symbol: str, today: date) -> list[dict]:
    try:
        rows = yf.Ticker("BRK-B" if symbol == "BRK.B" else symbol).get_earnings_dates(limit=8)
    except Exception:
        return []
    if not isinstance(rows, pd.DataFrame) or "Reported EPS" not in rows:
        return []
    observed = datetime.now(UTC)
    reports = []
    for when, row in rows.iterrows():
        if not isinstance(when, pd.Timestamp) or pd.isna(when) or when.tzinfo is None:
            continue
        when = when.to_pydatetime().astimezone(UTC)
        day = when.astimezone(_EASTERN).date()
        eps = earnings_decimal(row["Reported EPS"])
        if eps is not None and 0 <= (today - day).days <= 7 and when <= observed:
            reports.append({
                "release_date": day.isoformat(), "provider_release_time": when.isoformat(),
                "observed_at": observed.isoformat(), "eps_actual": eps,
            })
    return reports


def archive_earnings(
    technical: ArchiveRecord, trade: ArchiveRecord, previous: ArchiveRecord | None,
) -> ArchiveRecord:
    calendar = technical.payload.get("earnings_calendar")
    if not isinstance(calendar, dict):
        return technical
    observed = technical.ingested_at
    today = observed.astimezone(_EASTERN).date()
    prior = previous.payload.get("earnings_observations") if previous else None
    prior = prior if isinstance(prior, dict) else {}
    first_day = (today - timedelta(days=120)).isoformat()
    forecasts = {
        row["release_date"]: row for row in _items(prior, "forecasts")
        if isinstance(row, dict) and isinstance(row.get("release_date"), str)
        and row["release_date"] >= first_day
    }
    reports = {
        row["release_date"]: row for row in _items(prior, "reports")
        if isinstance(row, dict) and isinstance(row.get("release_date"), str)
        and row["release_date"] >= first_day
    }
    dates = calendar.get("dates")
    expected = calendar.get("estimates")
    if isinstance(dates, list) and len(dates) == 1 and isinstance(dates[0], str) and (
        today.isoformat() < dates[0] and isinstance(expected, dict) and expected
    ):
        forecasts[dates[0]] = {
            "release_date": dates[0], "observed_at": observed.isoformat(),
            "reference_price_usd": trade.payload.get("price_usd"),
            "reference_trade_at": trade.event_time.isoformat(),
        } | expected
    if (isinstance(dates, list) and today.isoformat() in dates) or any(
        (today - timedelta(days=7)).isoformat() <= day <= today.isoformat() and day not in reports
        for day in forecasts
    ):
        for row in _reported_eps(technical.symbol, today):
            reports.setdefault(row["release_date"], row)
            observed = max(observed, datetime.fromisoformat(row["observed_at"]))
    if not forecasts and not reports:
        return technical
    return technical.model_copy(update={"ingested_at": observed, "available_at": observed, "payload": technical.payload | {
        "earnings_observations": {
            "forecasts": [forecasts[key] for key in sorted(forecasts)[-8:]],
            "reports": [reports[key] for key in sorted(reports)[-8:]],
        },
    }})


def describe_earnings(payload: dict, as_of: datetime, trade: dict | None) -> dict:
    """Compare only an actual with a forecast frozen before its exact release date."""
    data: dict = {}
    forecasts = {}
    for row in _items(payload, "forecasts"):
        if not isinstance(row, dict):
            continue
        try:
            day = date.fromisoformat(row["release_date"])
            observed = datetime.fromisoformat(row["observed_at"])
            if observed <= as_of and observed.astimezone(_EASTERN).date() < day:
                forecasts[day] = row
        except (KeyError, TypeError, ValueError):
            continue
    data["frozen_estimates"] = [forecasts[day] for day in sorted(forecasts)]
    reports = []
    for row in _items(payload, "reports"):
        if not isinstance(row, dict):
            continue
        try:
            day = date.fromisoformat(row["release_date"])
            reported = datetime.fromisoformat(row["provider_release_time"])
            observed = datetime.fromisoformat(row["observed_at"])
            if not reported <= observed <= as_of or reported.astimezone(_EASTERN).date() != day:
                continue
        except (KeyError, TypeError, ValueError):
            continue
        result = row.copy()
        forecast = forecasts.get(day)
        if forecast is not None:
            actual, estimate = earnings_decimal(row.get("eps_actual")), earnings_decimal(forecast.get("eps_estimate"))
            if actual is not None and estimate is not None:
                result["eps_actual_minus_frozen_estimate"] = format(Decimal(actual) - Decimal(estimate), "f")
            if trade is not None:
                try:
                    traded = datetime.fromisoformat(trade["event_time"])
                    reference_at = datetime.fromisoformat(forecast["reference_trade_at"])
                    reference = earnings_decimal(forecast.get("reference_price_usd"))
                    last = earnings_decimal(trade["payload"].get("price_usd"))
                    if reference_at < reported <= traded <= as_of and (
                        reference and last and Decimal(reference) > 0 and Decimal(last) > 0
                    ):
                        difference = (Decimal(last) / Decimal(reference) - 1) * 100
                        result["price_move_since_frozen_reference_pct"] = format(difference, ".4f")
                except (KeyError, TypeError, ValueError):
                    pass
        reports.append(result)
    data["reported_eps"] = reports
    return data
