"""Financial contracts. All intents in this milestone are research-only."""

import re
from collections.abc import Sequence
from dataclasses import dataclass
from datetime import datetime
from decimal import Decimal, Inexact, localcontext
from fractions import Fraction
from typing import Annotated, Literal, Self
from uuid import UUID

from pydantic import (
    BaseModel,
    BeforeValidator,
    ConfigDict,
    Field,
    PlainSerializer,
    WithJsonSchema,
    field_validator,
    model_validator,
)

DECIMAL_PATTERN = r"^(?:0|[1-9][0-9]{0,11})(?:\.[0-9]{1,8})?$"
SWING_MAX_ENTRY_HOURS = 72


def _require_specified_research_setting(value):
    if value is None:
        raise ValueError("omit this field when using the default research strategy")
    return value


JUPITER_PORTFOLIO_PROFILE = "jupiter_portfolio_v1"
_ResearchProfile = Literal["swing_3d_v1", "swing_3d_early_entry_v1", "jupiter_portfolio_v1"]
StrategyProfile = Annotated[
    _ResearchProfile | None,
    BeforeValidator(_require_specified_research_setting, json_schema_input_type=_ResearchProfile),
]
_ReserveBasisPoints = Annotated[int, Field(strict=True, ge=1, le=9999)]
AddOnlyCashReserveBPS = Annotated[
    _ReserveBasisPoints | None,
    BeforeValidator(_require_specified_research_setting, json_schema_input_type=_ReserveBasisPoints),
]


def _serialize_decimal(value: Decimal) -> str:
    if value.is_zero():
        exponent = value.as_tuple().exponent
        if -8 <= exponent < 0:
            return format(value.copy_abs(), "f")
        return "0"

    amount = format(value, "f")
    _, _, fraction = amount.partition(".")
    # Validation bounds significant fractional digits. Only surplus zeroes can extend the scale.
    if len(fraction) > 8:
        return amount.rstrip("0").rstrip(".")
    return amount


DecimalWire = Annotated[
    Decimal,
    PlainSerializer(_serialize_decimal, return_type=str),
    WithJsonSchema({"type": "string", "pattern": DECIMAL_PATTERN}, mode="serialization"),
]
Money = Annotated[DecimalWire, Field(ge=0, max_digits=20, decimal_places=8)]
Symbol = Annotated[str, Field(pattern=r"^[A-Z][A-Z0-9.\-]{0,15}$")]
NonEmpty = Annotated[str, Field(min_length=1)]


class Contract(BaseModel):
    model_config = ConfigDict(
        extra="forbid",
        allow_inf_nan=False,
        frozen=True,
        json_schema_serialization_defaults_required=True,
    )


class Position(Contract):
    symbol: Symbol
    instrument_id: NonEmpty
    quantity: Annotated[DecimalWire, Field(gt=0, max_digits=20, decimal_places=8)]
    mark_price_usd: Annotated[DecimalWire, Field(gt=0, max_digits=20, decimal_places=8)]

    @property
    def value_usd(self) -> Decimal:
        return self.quantity * self.mark_price_usd


class PortfolioSnapshot(Contract):
    snapshot_id: UUID
    as_of: datetime
    currency: Literal["USD"] = "USD"
    cash_asset: Literal["USDC", "USD"] = "USDC"
    cash_usd: Money
    reserved_cash_usd: Money = Decimal("0")
    max_position_pct: Annotated[
        DecimalWire, Field(gt=0, le=1, max_digits=20, decimal_places=8)
    ] = Decimal("1")
    positions: tuple[Position, ...] = ()

    @field_validator("as_of")
    @classmethod
    def timezone_required(cls, value: datetime) -> datetime:
        if value.utcoffset() is None:
            raise ValueError("as_of must include a timezone")
        return value

    @model_validator(mode="after")
    def coherent_book(self) -> Self:
        if self.reserved_cash_usd > self.cash_usd:
            raise ValueError("reserved cash exceeds cash balance")
        if len({p.symbol for p in self.positions}) != len(self.positions):
            raise ValueError("duplicate positions; consolidate by underlying before analysis")
        return self

    @property
    def equity_usd(self) -> Decimal:
        return self.cash_usd + sum((p.value_usd for p in self.positions), Decimal("0"))

    @property
    def available_cash_usd(self) -> Decimal:
        return self.cash_usd - self.reserved_cash_usd


ReviewAfterHours = Annotated[int, Field(ge=1, le=8_760, strict=True)]
Confidence = Annotated[float, Field(ge=0, le=1, strict=True)]
ExpectedReturnPct = Annotated[float, Field(strict=True)]


class Horizon(Contract):
    min_hours: Annotated[int, Field(gt=0, strict=True)]
    max_hours: Annotated[int, Field(gt=0, strict=True)]
    review_after_hours: Annotated[
        ReviewAfterHours | None,
        WithJsonSchema({"type": "integer", "minimum": 1, "maximum": 8_760}, mode="serialization"),
    ] = Field(default=None, exclude_if=lambda value: value is None)

    @model_validator(mode="after")
    def ordered(self) -> Self:
        if self.min_hours > self.max_hours:
            raise ValueError("minimum horizon exceeds maximum")
        return self


class FollowUp(Contract):
    delay_seconds: Annotated[int, Field(ge=1, le=2_147_483_647, strict=True)]
    interval_seconds: Annotated[int, Field(ge=1, le=2_147_483_647, strict=True)]
    max_checks: Annotated[int, Field(ge=1, le=2_147_483_647, strict=True)]
    price_operator: Literal["at_or_above", "at_or_below"] | None
    source: Literal["timer", "jupiter_bid", "session_close", "sec_earnings", "intraday_breakout"] | None = Field(
        default=None, exclude_if=lambda value: value is None,
    )
    price_usd: Annotated[
        Money, WithJsonSchema({"type": "string", "pattern": DECIMAL_PATTERN}, mode="validation")
    ] | None

    @field_validator("price_usd", mode="before")
    @classmethod
    def price_wire(cls, value):
        if value is not None and not isinstance(value, Decimal) and (
            not isinstance(value, str) or re.fullmatch(DECIMAL_PATTERN, value) is None
        ):
            raise ValueError("follow-up price must be a decimal string")
        return value

    @model_validator(mode="after")
    def coherent_price(self) -> Self:
        if (self.price_operator is None) != (self.price_usd is None) or self.price_usd == 0:
            raise ValueError("a price trigger requires both a direction and a positive USD price")
        kind = self.trigger_source
        if (kind in {"jupiter_bid", "session_close"}) != (self.price_usd is not None):
            raise ValueError("the follow-up source does not match its price condition")
        return self

    @property
    def trigger_source(self) -> str:
        return self.source or ("jupiter_bid" if self.price_usd is not None else "timer")


class HoldWatch(Contract):
    rank: Annotated[int, Field(ge=1, le=5, strict=True)]
    expires_after_seconds: Annotated[int, Field(ge=1, le=3600, strict=True)]
    confirmation: Annotated[NonEmpty, Field(max_length=240)]


class IntentProposal(Contract):
    symbol: Symbol
    action: Literal["BUY", "SELL", "HOLD", "ADD", "REDUCE"]
    # Structured output uses the validation schema. Reuse the wire grammar
    # instead of Pydantic's Decimal regex with lookaheads.
    notional_usd: Annotated[
        Money, WithJsonSchema({"type": "string", "pattern": DECIMAL_PATTERN}, mode="validation")
    ]
    confidence: Confidence | None
    expected_return_pct: ExpectedReturnPct | None
    horizon: Horizon
    thesis: Annotated[tuple[NonEmpty, ...], Field(min_length=1)]
    invalidation_conditions: Annotated[tuple[NonEmpty, ...], Field(min_length=1)]
    evidence_ids: tuple[NonEmpty, ...]
    max_execution_cost_bps: Annotated[int, Field(ge=0, le=1000, strict=True)]
    follow_up: FollowUp | None = Field(default=None, exclude_if=lambda value: value is None)
    hold_watch: HoldWatch | None = Field(default=None, exclude_if=lambda value: value is None)

    @model_validator(mode="after")
    def action_amount(self) -> Self:
        if self.action == "HOLD":
            if self.notional_usd != 0:
                raise ValueError("HOLD must have zero notional")
        elif self.notional_usd <= 0 or self.confidence is None or self.expected_return_pct is None:
            raise ValueError("non-HOLD requires positive notional and explicit model estimates")
        return self


class IntentProposals(Contract):
    intents: Annotated[tuple[IntentProposal, ...], Field(min_length=1)]

    @staticmethod
    def model_response_schema() -> dict:
        """Export the strict provider schema for portfolio allocation."""
        return _ProviderIntentProposals.model_json_schema(mode="validation")


class _ProviderHorizon(Horizon):
    # Structured Outputs requires the key even when there is no scheduled review.
    review_after_hours: ReviewAfterHours | None


class _ProviderFollowUp(FollowUp):
    source: Literal["timer", "jupiter_bid", "session_close", "sec_earnings", "intraday_breakout"] | None


class _ProviderHold(IntentProposal):
    action: Literal["HOLD"]
    horizon: _ProviderHorizon
    follow_up: _ProviderFollowUp | None
    hold_watch: HoldWatch | None


class _ProviderTrade(IntentProposal):
    action: Literal["BUY", "SELL", "ADD", "REDUCE"]
    confidence: Confidence
    expected_return_pct: ExpectedReturnPct
    horizon: _ProviderHorizon
    evidence_ids: Annotated[tuple[NonEmpty, ...], Field(min_length=1)]
    follow_up: _ProviderFollowUp | None
    hold_watch: None


class _ProviderIntentProposals(Contract):
    # The plain union emits anyOf inside the response object, supported by the provider.
    intents: Annotated[tuple[_ProviderHold | _ProviderTrade, ...], Field(min_length=1)]


class TradeIntent(IntentProposal):
    decision_id: UUID


def validate_hold_watch(intents: Sequence[IntentProposal]) -> None:
    ranked = [intent for intent in intents if intent.hold_watch is not None]
    ranks = sorted(intent.hold_watch.rank for intent in ranked)
    if ranks and (ranks != list(range(1, len(ranks) + 1)) or any(intent.action != "HOLD" for intent in intents)):
        raise ValueError("hold_watch requires a portfolio HOLD and consecutive ranks starting at 1")
    if any(not intent.evidence_ids or not intent.hold_watch.confirmation.strip() for intent in ranked):
        raise ValueError("a HOLD candidate requires a confirmation and cited evidence")
    if any(intent.follow_up is not None and intent.follow_up.trigger_source == "intraday_breakout"
           for intent in intents) and any(intent.action != "HOLD" for intent in intents):
        raise ValueError("an intraday breakout check requires a portfolio HOLD")


class DecisionBatch(Contract):
    schema_version: Literal["0.1"] = "0.1"
    execution_mode: Literal["research"] = "research"
    run_id: UUID
    portfolio_snapshot_id: UUID
    as_of: datetime
    created_at: datetime
    expires_at: datetime
    evidence_hashes: dict[NonEmpty, Annotated[str, Field(pattern=r"^[0-9a-f]{64}$")]]
    intents: Annotated[tuple[TradeIntent, ...], Field(min_length=1)]

    @field_validator("as_of", "created_at", "expires_at")
    @classmethod
    def timezone_required(cls, value: datetime) -> datetime:
        if value.utcoffset() is None:
            raise ValueError("batch timestamps must include a timezone")
        return value

    @model_validator(mode="after")
    def coherent_batch(self) -> Self:
        if self.as_of > self.created_at or self.expires_at <= self.created_at:
            raise ValueError("batch timestamps out of order")
        if len({i.symbol for i in self.intents}) != len(self.intents):
            raise ValueError("duplicate symbols")
        if len({i.decision_id for i in self.intents}) != len(self.intents):
            raise ValueError("duplicate decision IDs")
        validate_hold_watch(self.intents)
        for intent in self.intents:
            if intent.action != "HOLD" and not intent.evidence_ids:
                raise ValueError("non-HOLD requires evidence")
            if any(ref not in self.evidence_hashes for ref in intent.evidence_ids):
                raise ValueError("unknown evidence reference")
        return self


@dataclass(frozen=True)
class AddOnlyCashLimits:
    equity_usd: Decimal
    available_cash_usd: Decimal
    target_usd: Decimal
    max_total_buy_usd: Decimal
    max_total_buy_and_add_usd: Decimal

    def validate(self, proposals: tuple[IntentProposal, ...]) -> None:
        buy_total = Fraction(0)
        add_total = Fraction(0)
        for proposal in proposals:
            if proposal.action == "BUY":
                buy_total += Fraction(proposal.notional_usd)
            elif proposal.action == "ADD":
                add_total += Fraction(proposal.notional_usd)
        if buy_total > self.max_total_buy_usd:
            raise ValueError("BUY proposals exceed cash available outside the add-only cash reserve")
        if buy_total + add_total > self.max_total_buy_and_add_usd:
            raise ValueError("BUY and ADD proposals exceed the add-only cash reserve spending limit")


def add_only_cash_limits(portfolio: PortfolioSnapshot, reserve_bps: int) -> AddOnlyCashLimits:
    with localcontext() as exact:
        # A mark times quantity has up to 40 wire digits. Allow for the sum
        # of positions and the basis point multiplier without rounding.
        exact.prec = 48 + len(str(len(portfolio.positions) + 1))
        exact.traps[Inexact] = True
        equity = portfolio.equity_usd
        available = portfolio.available_cash_usd
        target = equity * reserve_bps / 10_000
        non_reserve = max(available - target, Decimal(0))
    total_limit = available if portfolio.cash_usd <= target else non_reserve
    return AddOnlyCashLimits(equity, available, target, non_reserve, total_limit)


def validate_strategy_horizons(
    proposals: tuple[IntentProposal, ...], profile: StrategyProfile,
    portfolio: PortfolioSnapshot | None = None,
) -> None:
    if profile == JUPITER_PORTFOLIO_PROFILE:
        actionable = [p for p in proposals if p.action != "HOLD"]
        if len(actionable) > 1 or (
            actionable and actionable[0].action == "BUY" and portfolio is not None and portfolio.positions
        ):
            raise ValueError("Jupiter requires at most one action and allows one open position")
        holdings = {p.symbol for p in portfolio.positions} if portfolio is not None else set()
        for proposal in proposals:
            keeps_position = proposal.action in {"BUY", "ADD", "REDUCE"} or (
                proposal.action == "HOLD" and proposal.symbol in holdings
            )
            if keeps_position and proposal.horizon.review_after_hours is None:
                raise ValueError("Jupiter requires the next review time for a position")
        return
    if profile is not None and any(
        p.action in {"BUY", "ADD"} and p.horizon.max_hours > SWING_MAX_ENTRY_HOURS
        for p in proposals
    ):
        raise ValueError(f"{profile} BUY or ADD horizon exceeds {SWING_MAX_ENTRY_HOURS} hours")


def validate_proposals(
    proposals: list[IntentProposal] | tuple[IntentProposal, ...],
    portfolio: PortfolioSnapshot,
    symbols: list[str] | tuple[str, ...],
) -> None:
    """Reject inconsistent proposals; never silently turn them into another action."""
    proposed = [p.symbol for p in proposals]
    if len(set(proposed)) != len(proposed):
        raise ValueError("duplicate decisions for the same underlying")
    if set(proposed) != set(symbols):
        raise ValueError("decision symbols must exactly match requested symbols")
    holdings = {p.symbol: p for p in portfolio.positions}
    total_buys = Decimal("0")
    for intent in proposals:
        held = holdings.get(intent.symbol)
        if intent.action == "HOLD":
            continue
        if not intent.evidence_ids:
            raise ValueError("non-HOLD requires evidence")
        if intent.action == "BUY" and held is not None:
            raise ValueError("BUY for a held asset must be ADD")
        if intent.action in {"ADD", "SELL", "REDUCE"} and held is None:
            raise ValueError("action requires a held position")
        if intent.action in {"BUY", "ADD"}:
            existing = held.value_usd if held else Decimal("0")
            if existing + intent.notional_usd > portfolio.equity_usd * portfolio.max_position_pct:
                raise ValueError("position concentration limit exceeded")
            total_buys += intent.notional_usd
        elif held is not None:
            if intent.action == "SELL" and intent.notional_usd != held.value_usd:
                raise ValueError("SELL must close the full held marked value; otherwise REDUCE")
            if intent.action == "REDUCE" and intent.notional_usd >= held.value_usd:
                raise ValueError("REDUCE must be smaller than the held marked value")
    if total_buys > portfolio.available_cash_usd:
        raise ValueError("batch exceeds available cash; future sale proceeds are unavailable")
