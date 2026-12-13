"""Compare a validated paper research proposal with its frozen portfolio."""

from collections.abc import Callable
from datetime import date
from decimal import Decimal, localcontext
from typing import Annotated, Literal

from pydantic import Field, TypeAdapter, model_validator

from tradingbot.contracts import Contract, Symbol, TradeIntent
from tradingbot.prepared_analysis import PreparedMarket, run_market_risk


class RiskMetrics(Contract):
    annualized_volatility_pct: Annotated[float, Field(strict=True, ge=0, allow_inf_nan=False)]
    max_drawdown_pct: Annotated[float, Field(strict=True, ge=-100, le=0, allow_inf_nan=False)]


class AvailableTradeRisk(Contract):
    status: Literal["available"]
    from_date: date
    to_date: date
    returns: Annotated[int, Field(strict=True, ge=20, le=125)]
    before: RiskMetrics
    after: RiskMetrics

    @model_validator(mode="after")
    def ordered_window(self):
        if self.to_date <= self.from_date or (self.to_date - self.from_date).days < self.returns:
            raise ValueError("invalid portfolio risk observation window")
        return self


class MissingTradeRiskHistory(Contract):
    status: Literal["missing_position_history"]
    symbols: Annotated[list[Symbol], Field(min_length=1, json_schema_extra={"uniqueItems": True})]

    @model_validator(mode="after")
    def unique_symbols(self):
        if len(set(self.symbols)) != len(self.symbols):
            raise ValueError("duplicate symbols in portfolio risk coverage")
        return self


class UnavailableTradeRisk(Contract):
    status: Literal["no_proposed_trade", "insufficient_shared_history"]


TradeRisk = Annotated[
    AvailableTradeRisk | MissingTradeRiskHistory | UnavailableTradeRisk,
    Field(discriminator="status"),
]
TRADE_RISK_WIRE = TypeAdapter(TradeRisk)


def compare_trade_risk(
    market: PreparedMarket, intents: tuple[TradeIntent, ...], *,
    ensure_active: Callable[[], None], timeout: float,
) -> TradeRisk:
    trades = [intent for intent in intents if intent.action != "HOLD"]
    if not trades:
        return UnavailableTradeRisk(status="no_proposed_trade")

    positions = {symbol: Decimal(value) for symbol, value in market.inputs["positions"].items()}
    cash = Decimal(market.inputs["cash"])
    with localcontext() as exact:
        exact.prec = 60
        for trade in trades:
            change = trade.notional_usd if trade.action in ("BUY", "ADD") else -trade.notional_usd
            positions[trade.symbol] = positions.get(trade.symbol, Decimal(0)) + change
            cash -= change
    if not market.inputs["histories"]:
        return MissingTradeRiskHistory(status="missing_position_history", symbols=sorted(positions))

    after = {"positions": {symbol: str(value) for symbol, value in positions.items()}, "cash": str(cash)}
    comparison = run_market_risk(
        market.inputs | {"after": after}, ensure_active=ensure_active, timeout=timeout,
    )
    return TRADE_RISK_WIRE.validate_python(comparison)
