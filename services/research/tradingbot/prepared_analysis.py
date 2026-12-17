"""Build allocator evidence from local observations received before a portfolio cutoff."""

import json
from collections import defaultdict
from collections.abc import Callable
from dataclasses import dataclass
from datetime import date
from pathlib import Path
from zoneinfo import ZoneInfo

from tradingbot.adapters.tradingagents_worker import WorkerEngineError, run_engine_bridge
from tradingbot.contracts import PortfolioSnapshot
from tradingbot.earnings_observations import describe_earnings
from tradingbot.market_capture import BENCHMARK_RECORD, BENCHMARK_SYMBOL, current_equity_price
from tradingbot.security_identity import StablePointInTimeSnapshot
from tradingbot.snapshots import ArchiveRecord, PointInTimeSnapshot, load_snapshot

REPORTS_BY_KIND = {"bar": "market_report", "filing": "fundamentals_report", "news": "news_report"}
MAX_REPORT_BYTES = 64 * 1024
MAX_PREPARED_COMPLETION_BYTES = 8 * 1024**2
# Leave room in the completion and Telegram report for the generated batch,
# provenance and response envelope.
_MAX_PREPARED_EVIDENCE_WIRE_BYTES = MAX_PREPARED_COMPLETION_BYTES - 1024**2
MARKET_CONTEXT_VERSION = "tradingagents-archived-risk-v2"
_ADJUSTED_CLOSES = "yahoo_adjusted_closes"
_EASTERN = ZoneInfo("America/New_York")


class PreparedEvidenceTooLarge(ValueError):
    """The prepared evidence will not fit in a research completion."""


def check_prepared_completion_size(reports: dict[str, dict[str, str]]) -> None:
    # The report texts are themselves JSON. Count their escaped wire bytes
    # before requesting a paid model permit.
    encoded = json.dumps(reports, ensure_ascii=True, separators=(",", ":")).encode("ascii")
    if len(encoded) > _MAX_PREPARED_EVIDENCE_WIRE_BYTES:
        raise PreparedEvidenceTooLarge("prepared research evidence exceeds the completion budget")


@dataclass
class PreparedMarket:
    reports: dict[str, dict[str, str]]
    inputs: dict
    earnings: dict


def prepare_market_input(
    reports: dict[str, dict[str, str]],
    portfolio: PortfolioSnapshot,
    snapshot: StablePointInTimeSnapshot,
) -> PreparedMarket:
    """Build the model's compact view from the exact records saved for audit."""
    prompt_reports = {symbol: blocks.copy() for symbol, blocks in reports.items()}
    histories = {}
    earnings = {symbol: {"status": "unavailable"} for symbol in reports}
    benchmark = None
    session_date = portfolio.as_of.astimezone(_EASTERN).date()
    for symbol, blocks in prompt_reports.items():
        market = json.loads(blocks["market_report"])
        earnings_observations = None
        last_trade = None
        archived_benchmark = market.pop("benchmark", None)
        if archived_benchmark is not None:
            payload = archived_benchmark["payload"]
            benchmark = {
                "last_session": payload.get("session_date"),
                "closes": payload.get(_ADJUSTED_CLOSES),
            }
        for record in market["records"]:
            payload = record["payload"]
            closes = payload.pop(_ADJUSTED_CLOSES, None)
            calendar = payload.pop("earnings_calendar", None)
            archived_earnings = payload.pop("earnings_observations", None)
            if record["provider"] == "yahoo-finance" and record["record_id"] == "market-price":
                last_trade = record
            if (
                record["provider"] == "yahoo-finance"
                and record["record_id"] == "completed-daily-technical"
                and payload.get("currency") == "USD"
                and payload.get("event_time_basis") == "daily_bar_label"
            ):
                if isinstance(archived_earnings, dict):
                    earnings_observations = archived_earnings
                if closes is not None:
                    histories[symbol] = {
                        "history_after": snapshot.history_bound(symbol).isoformat(),
                        "last_session": payload.get("session_date"),
                        "closes": closes,
                    }
                if isinstance(calendar, dict) and calendar.get("status") == "provider_estimate":
                    days = calendar.get("dates")
                    if isinstance(days, list) and 1 <= len(days) <= 2:
                        try:
                            dates = sorted({date.fromisoformat(day) for day in days})
                        except (TypeError, ValueError):
                            continue
                        if dates[-1] >= session_date:
                            earnings[symbol] = {
                                "status": "provider_estimate", "dates": [day.isoformat() for day in dates],
                                "observed_at": record["ingested_at"],
                            }
        if earnings_observations is not None:
            earnings[symbol].update(describe_earnings(earnings_observations, portfolio.as_of, last_trade))
        blocks["market_report"] = json.dumps(market, ensure_ascii=True, separators=(",", ":"))

    return PreparedMarket(prompt_reports, {
        "as_of": portfolio.as_of.isoformat(),
        "symbols": list(reports),
        "histories": histories,
        "benchmark": benchmark,
        "positions": {position.symbol: str(position.value_usd) for position in portfolio.positions},
        "cash": str(portfolio.cash_usd),
    }, earnings)


def calculate_market_context(
    market: PreparedMarket, *, ensure_active: Callable[[], None], timeout: float,
) -> dict:
    inputs = market.inputs
    if not inputs["histories"] and inputs["benchmark"] is None:
        missing = list(inputs["positions"])
        risk = {
            "instruments": dict.fromkeys(market.reports, {"status": "adjusted_history_unavailable"}),
            "portfolio": {"status": "missing_position_history", "symbols": missing}
            if missing else {"status": "cash_only"},
            "benchmark": {"symbol": BENCHMARK_SYMBOL, "status": "adjusted_history_unavailable"},
        }
    else:
        risk = run_market_risk(inputs, ensure_active=ensure_active, timeout=timeout)
    return risk | {"earnings_calendar": market.earnings}


def run_market_risk(inputs: dict, *, ensure_active: Callable[[], None], timeout: float) -> dict:
    def reject_call(_request: dict) -> dict:
        raise WorkerEngineError("Unexpected model call from archived TradingAgents calculations")

    return run_engine_bridge(
        "market_risk.mjs", inputs, reject_call, ensure_active=ensure_active, timeout=timeout,
    )


def load_prepared_reports(
    path: Path, digest: str, book: PortfolioSnapshot, symbols: list[str]
) -> tuple[PointInTimeSnapshot, dict[str, dict[str, str]]]:
    snapshot = load_snapshot(
        path.parent, {"ref": path.name, "sha256": digest}, book.as_of,
        symbols=symbols, visibility="locally_ingested",
    )
    return snapshot, build_prepared_reports(snapshot, symbols)


def build_prepared_reports(
    snapshot: PointInTimeSnapshot, symbols: list[str], *, latest_per_kind: int | None = None,
) -> dict[str, dict[str, str]]:
    requested = set(symbols)
    grouped: dict[tuple[str, str], list[ArchiveRecord]] = defaultdict(list)
    benchmark = None
    for item in snapshot.records:
        if item.symbol is not None and item.symbol in requested and item.kind in REPORTS_BY_KIND:
            grouped[item.symbol, item.kind].append(item)
        elif (
            item.kind == "macro" and item.symbol is None and item.provider == "yahoo-finance"
            and item.record_id == BENCHMARK_RECORD and item.payload.get("benchmark") == BENCHMARK_SYMBOL
            and item.payload.get("currency") == "USD" and item.payload.get("event_time_basis") == "daily_bar_label"
            and latest_per_kind is None and isinstance(snapshot, StablePointInTimeSnapshot)
        ):
            benchmark = item.model_dump(mode="json")

    as_of = snapshot.as_of.isoformat()
    reports: dict[str, dict[str, str]] = {}
    for symbol in symbols:
        reports[symbol] = {}
        for kind, field in REPORTS_BY_KIND.items():
            records = grouped.get((symbol, kind))
            if not records:
                raise ValueError(f"{symbol}: prepared data is missing an available {kind} record")
            if latest_per_kind is not None:
                records = sorted(records, key=lambda item: (item.available_at, item.key()))
                records = records[-latest_per_kind:]
            market_price = next(
                (record for record in records
                 if kind == "bar" and record.provider == "yahoo-finance" and record.record_id == "market-price"),
                None,
            )
            evidence = json.dumps(
                {
                    "as_of": as_of,
                    "archive_source_mode": snapshot.source_mode,
                    "records": [item.model_dump(mode="json") for item in records],
                }
                | ({"benchmark": benchmark} if kind == "bar" and benchmark is not None else {})
                | ({"current_equity_price": current_equity_price(market_price, snapshot.as_of)}
                   if market_price is not None else {}),
                ensure_ascii=True, separators=(",", ":"), sort_keys=True,
            )
            if len(evidence) > MAX_REPORT_BYTES:
                raise ValueError(f"{symbol}: prepared {kind} evidence exceeds the report byte limit")
            reports[symbol][field] = evidence
    return reports
