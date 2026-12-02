package phoenix_study

import (
	"errors"
	"math"
	"math/big"
	"regexp"
	"strings"

	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/phoenix_market"
)

type scenario struct {
	Notional string
	Quote    map[string]any
}

var marketDecimal = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,23})(\.[0-9]{1,24})?$`)

func estimate(p plan, market phoenix_market.Snapshot) (scenario, error) {
	lev, err := sizeLeverage(p.Quantity, market.BaseLotDecimals, market.LeverageTiers)
	if err != nil {
		return scenario{}, err
	}
	mark, index, tick, err := marketPrices(market)
	if err != nil {
		return scenario{}, err
	}
	factor, err := contract.Amount(market.MaintenanceFactorBPS)
	if err != nil || !factor.IsInt() || !factor.Num().IsInt64() || factor.Sign() <= 0 ||
		factor.Cmp(big.NewRat(10_000, 1)) > 0 {
		return scenario{}, errors.New("invalid Phoenix maintenance risk factor")
	}
	maintenanceFactor := int(factor.Num().Int64())
	entry, notional, executionBPS, err := execution(p.Quantity, market, tick)
	if err != nil {
		return scenario{}, err
	}
	basis := new(big.Rat).Abs(new(big.Rat).Sub(mark, index))
	basisBPS, err := boundedBPS(new(big.Rat).Mul(new(big.Rat).Quo(basis, index), big.NewRat(10_000, 1)))
	if err != nil {
		return scenario{}, errors.New("Phoenix mark basis exceeds the route contract")
	}
	fundingForecast, fundingStress, err := funding(p.Horizon, *p.FundingStress, market, entry, mark, index)
	if err != nil {
		return scenario{}, err
	}
	marginMode := "isolated"
	if market.IsolatedOnly {
		marginMode = "strict_isolated"
	}
	return scenario{Notional: decimal(notional), Quote: map[string]any{
		"observation": map[string]any{
			"observation_sha256": market.SHA256,
			"market_id":          "phoenix-" + market.MarketPubkey,
			"observed_at":        market.ObservedAt.UTC(),
			"available_at":       market.AvailableAt.UTC(),
		},
		"external_session_until": market.ExternalSessionUntil.UTC(),
		"mark_basis_bps":         basisBPS,
		"margin_mode":            marginMode,
		"venue_max_leverage":     lev,
		"maintenance_margin_bps": (maintenanceFactor + lev - 1) / lev,
		"long":                   nil,
		"short": map[string]any{
			"execution": map[string]int{"base_bps": executionBPS, "stress_bps": max(*p.ExecutionStress, executionBPS)},
			"basis":     map[string]int{"base_bps": basisBPS, "stress_bps": max(*p.BasisStress, basisBPS)},
			"funding":   map[string]int{"forecast_bps": fundingForecast, "stress_bps": fundingStress},
		},
		"phoenix_liquidation": map[string]any{
			"entry_price_usd":        decimal(entry),
			"mark_price_usd":         decimal(mark),
			"price_tick_usd":         decimal(tick),
			"maintenance_factor_bps": maintenanceFactor,
		},
	}}, nil
}

func marketPrices(market phoenix_market.Snapshot) (mark, index, tick *big.Rat, err error) {
	mark, markErr := marketAmount(market.MarkUSD)
	index, indexErr := marketAmount(market.IndexUSD)
	tick, tickErr := contract.Amount(market.TickUSD)
	if markErr != nil || indexErr != nil || tickErr != nil || mark.Sign() <= 0 || index.Sign() <= 0 ||
		tick.Sign() <= 0 || !new(big.Rat).Quo(mark, tick).IsInt() {
		return nil, nil, nil, errors.New("invalid Phoenix mark, index or price tick")
	}
	return mark, index, tick, nil
}

func sizeLeverage(quantity uint64, decimals int, tiers []phoenix_market.LeverageTier) (int, error) {
	if decimals < 0 || decimals > 18 {
		return 0, errors.New("unsupported Phoenix base-lot precision")
	}
	lots := quantity
	for range decimals {
		if lots > math.MaxUint64/10 {
			return 0, errors.New("Phoenix order size exceeds the base-lot range")
		}
		lots *= 10
	}
	var previous uint64
	var leverage int
	for _, tier := range tiers {
		if tier.MaxSizeBaseLots <= previous || tier.MaxLeverage < 1 || tier.MaxLeverage > 100 {
			return 0, errors.New("invalid Phoenix leverage tiers")
		}
		previous = tier.MaxSizeBaseLots
		if leverage == 0 && lots <= tier.MaxSizeBaseLots {
			leverage = tier.MaxLeverage
		}
	}
	if leverage == 0 {
		return 0, errors.New("Phoenix order size exceeds the largest leverage tier")
	}
	return leverage, nil
}

func execution(shares uint64, market phoenix_market.Snapshot, tick *big.Rat) (entry, notional *big.Rat, bps int, err error) {
	feeRate, err := marketAmount(market.TakerFeeRate)
	if err != nil || feeRate.Sign() < 0 || feeRate.Cmp(big.NewRat(1, 1)) >= 0 {
		return nil, nil, 0, errors.New("invalid Phoenix taker fee rate")
	}
	quantity := new(big.Rat).SetInt(new(big.Int).SetUint64(shares))
	baseScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(market.BaseLotDecimals)), nil)
	lotsPerUnit := new(big.Rat).SetInt(baseScale)
	open, bid, err := depthValue(market.Bids, quantity, tick, lotsPerUnit, true)
	if err != nil {
		return nil, nil, 0, err
	}
	cover, ask, err := depthValue(market.Asks, quantity, tick, lotsPerUnit, false)
	if err != nil {
		return nil, nil, 0, err
	}
	if bid.Cmp(ask) > 0 {
		return nil, nil, 0, errors.New("Phoenix bid and ask depth are crossed")
	}
	// Floor the short entry VWAP to the route's supported precision. Its
	// corresponding notional preserves the exact whole-share quantity.
	entry = floorDecimal(new(big.Rat).Quo(open, quantity))
	if entry.Sign() <= 0 {
		return nil, nil, 0, errors.New("Phoenix entry price falls below the route precision")
	}
	notional = new(big.Rat).Mul(entry, quantity)
	fees := new(big.Rat).Mul(new(big.Rat).Add(open, cover), feeRate)
	loss := new(big.Rat).Add(new(big.Rat).Sub(cover, notional), fees)
	bps, err = boundedBPS(new(big.Rat).Mul(new(big.Rat).Quo(loss, notional), big.NewRat(10_000, 1)))
	if err != nil {
		return nil, nil, 0, errors.New("Phoenix round-trip execution cost exceeds the route contract")
	}
	return entry, notional, bps, nil
}

func depthValue(levels []phoenix_market.Level, quantity, tick, lotsPerUnit *big.Rat, bids bool) (total, top *big.Rat, err error) {
	total = new(big.Rat)
	remaining := new(big.Rat).Set(quantity)
	var previous *big.Rat
	for _, level := range levels {
		price, priceErr := marketAmount(level.PriceUSD)
		size, sizeErr := marketAmount(level.Quantity)
		if priceErr != nil || sizeErr != nil || price.Sign() <= 0 || size.Sign() <= 0 {
			return nil, nil, errors.New("invalid Phoenix book level")
		}
		if !new(big.Rat).Quo(price, tick).IsInt() || !new(big.Rat).Mul(size, lotsPerUnit).IsInt() {
			return nil, nil, errors.New("Phoenix book level is outside its price or quantity grid")
		}
		if previous == nil {
			top = price
		} else if (bids && price.Cmp(previous) >= 0) || (!bids && price.Cmp(previous) <= 0) {
			return nil, nil, errors.New("Phoenix book depth is unsorted or has duplicate levels")
		}
		previous = price
		executed := size
		if remaining.Cmp(size) < 0 {
			executed = remaining
		}
		total.Add(total, new(big.Rat).Mul(price, executed))
		remaining.Sub(remaining, executed)
		if remaining.Sign() == 0 {
			return total, top, nil
		}
	}
	return nil, nil, errors.New("insufficient Phoenix depth for the requested whole-share size")
}

func funding(hours, stressFloor int, market phoenix_market.Snapshot, entry, mark, index *big.Rat) (forecast, stress int, err error) {
	hourly, err := marketAmount(market.CurrentFundingPct)
	if err != nil || market.FundingIntervalSeconds <= 0 {
		return 0, 0, errors.New("invalid Phoenix funding rate or settlement interval")
	}
	capPct, err := marketAmount(market.MaxFundingPct)
	if err != nil || capPct.Sign() <= 0 {
		return 0, 0, errors.New("invalid Phoenix funding cap")
	}
	// Positive Phoenix funding is paid by longs. The hourly payment uses
	// index price, while the published interval cap is relative to mark.
	// Express both amounts as basis points of the proposed entry notional.
	projected := new(big.Rat).Mul(hourly, big.NewRat(-100*int64(hours), 1))
	projected.Mul(projected, index).Quo(projected, entry)
	forecast, err = boundedBPS(projected)
	if err != nil {
		return 0, 0, errors.New("Phoenix funding forecast exceeds the route contract")
	}
	intervals := (hours*3600-1)/market.FundingIntervalSeconds + 1
	capped := new(big.Rat).Mul(capPct, big.NewRat(100*int64(intervals), 1))
	capped.Mul(capped, mark).Quo(capped, entry)
	venueStress, err := boundedBPS(capped)
	if err != nil {
		return 0, 0, errors.New("Phoenix funding stress exceeds the route contract")
	}
	return forecast, max(stressFloor, venueStress, forecast, -forecast), nil
}

func marketAmount(raw string) (*big.Rat, error) {
	if !marketDecimal.MatchString(raw) {
		return nil, errors.New("invalid Phoenix market decimal")
	}
	value, _ := new(big.Rat).SetString(raw)
	return value, nil
}

func boundedBPS(value *big.Rat) (int, error) {
	numerator := new(big.Int).Neg(value.Num())
	rounded := new(big.Int).Div(numerator, value.Denom())
	rounded.Neg(rounded)
	if !rounded.IsInt64() || rounded.Int64() < -10_000 || rounded.Int64() > 10_000 {
		return 0, errors.New("basis points exceed the route contract")
	}
	return int(rounded.Int64()), nil
}

func floorDecimal(value *big.Rat) *big.Rat {
	scale := big.NewInt(100_000_000)
	scaled := new(big.Int).Mul(value.Num(), scale)
	units := new(big.Int).Div(scaled, value.Denom())
	return new(big.Rat).SetFrac(units, scale)
}

func decimal(value *big.Rat) string {
	return strings.TrimRight(strings.TrimRight(value.FloatString(8), "0"), ".")
}
