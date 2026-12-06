package hyperliquid_study

import (
	"errors"
	"math/big"
	"regexp"
	"strconv"
	"strings"

	"tradingbot/trading-api/internal/contract"
)

type scenario struct {
	Notional string
	Quote    map[string]any
}

var fractionalRate = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,3})(\.[0-9]{1,24})?$`)

func estimate(p plan, market Snapshot) (scenario, error) {
	mark, markErr := contract.Amount(market.MarkUSD)
	oracle, oracleErr := contract.Amount(market.OracleUSD)
	if markErr != nil || oracleErr != nil || mark.Sign() <= 0 || oracle.Sign() <= 0 ||
		market.MaxLeverage < 1 || market.MaxLeverage >= 50 || market.SizeDecimals < 0 || market.SizeDecimals > 6 {
		return scenario{}, errors.New("invalid Hyperliquid market prices, leverage or lot precision")
	}
	feeBPS, err := contract.Amount(p.TakerFeeBPS)
	if err != nil {
		return scenario{}, errors.New("invalid Hyperliquid taker fee bound")
	}
	quantity := new(big.Rat).SetInt(new(big.Int).SetUint64(p.Quantity))
	lotScale := new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(market.SizeDecimals)), nil))
	entry, bid, _, err := depthValue(market.Bids, quantity, lotScale, true)
	if err != nil {
		return scenario{}, err
	}
	_, ask, cover, err := depthValue(market.Asks, quantity, lotScale, false)
	if err != nil {
		return scenario{}, err
	}
	if bid.Cmp(ask) >= 0 {
		return scenario{}, errors.New("Hyperliquid book is locked or crossed")
	}
	// The worst short bid is an executable floor for the whole size.
	notional := new(big.Rat).Mul(entry, quantity)
	notionalUSD := decimal(notional)
	if _, err := contract.Amount(notionalUSD); err != nil {
		return scenario{}, errors.New("Hyperliquid notional exceeds route precision")
	}
	fees := new(big.Rat).Add(notional, cover)
	fees.Mul(fees, feeBPS).Quo(fees, big.NewRat(10_000, 1))
	loss := new(big.Rat).Sub(cover, notional)
	loss.Add(loss, fees)
	executionBPS, ok := basisPoints(loss, notional)
	if !ok {
		return scenario{}, errors.New("Hyperliquid execution cost exceeds the route contract")
	}
	basis := new(big.Rat).Sub(mark, oracle)
	basis.Abs(basis)
	basisBPS, ok := basisPoints(basis, oracle)
	if !ok {
		return scenario{}, errors.New("Hyperliquid mark basis exceeds the route contract")
	}
	if !fractionalRate.MatchString(market.HourlyFunding) {
		return scenario{}, errors.New("invalid Hyperliquid hourly funding rate")
	}
	rate, _ := new(big.Rat).SetString(market.HourlyFunding)
	// Positive hourly funding is paid by longs on oracle notional.
	funding := new(big.Rat).Mul(rate, big.NewRat(-int64(p.Horizon), 1))
	funding.Mul(funding, oracle)
	fundingBPS, ok := basisPoints(funding, entry)
	if !ok {
		return scenario{}, errors.New("Hyperliquid funding forecast exceeds the route contract")
	}
	marginMode := "isolated"
	if market.StrictIsolated {
		marginMode = "strict_isolated"
	}
	return scenario{Notional: notionalUSD, Quote: map[string]any{
		"observation": map[string]any{
			"observation_sha256": market.SHA256,
			"market_id":          market.MarketID,
			"observed_at":        market.ObservedAt.UTC(),
			"available_at":       market.AvailableAt.UTC(),
		},
		"external_session_until": p.ExternalSessionUntil.UTC(),
		"mark_basis_bps":         basisBPS,
		"margin_mode":            marginMode,
		"venue_max_leverage":     market.MaxLeverage,
		"maintenance_margin_bps": (5_000 + market.MaxLeverage - 1) / market.MaxLeverage,
		"long":                   nil,
		"short": map[string]any{
			"execution": map[string]int{"base_bps": executionBPS, "stress_bps": max(*p.ExecutionStress, executionBPS)},
			"basis":     map[string]int{"base_bps": basisBPS, "stress_bps": max(*p.BasisStress, basisBPS)},
			"funding":   map[string]int{"forecast_bps": fundingBPS, "stress_bps": max(*p.FundingStress, fundingBPS, -fundingBPS)},
		},
		"hyperliquid_liquidation": map[string]any{
			"entry_price_usd": decimal(entry), "mark_price_usd": decimal(mark),
			"quantity": strconv.FormatUint(p.Quantity, 10), "size_decimals": market.SizeDecimals,
		},
	}}, nil
}

func depthValue(levels []Level, quantity, lotScale *big.Rat, bids bool) (worst, top, value *big.Rat, err error) {
	if len(levels) == 0 || len(levels) > 20 {
		return nil, nil, nil, errors.New("invalid Hyperliquid book depth")
	}
	value = new(big.Rat)
	remaining := new(big.Rat).Set(quantity)
	var previous *big.Rat
	for _, level := range levels {
		price, priceErr := contract.Amount(level.PriceUSD)
		size, sizeErr := contract.Amount(level.Quantity)
		if priceErr != nil || sizeErr != nil || price.Sign() <= 0 || size.Sign() <= 0 ||
			!new(big.Rat).Mul(size, lotScale).IsInt() {
			return nil, nil, nil, errors.New("invalid Hyperliquid order book level")
		}
		if previous == nil {
			top = price
		} else if (bids && price.Cmp(previous) >= 0) || (!bids && price.Cmp(previous) <= 0) {
			return nil, nil, nil, errors.New("Hyperliquid book depth is unsorted or has duplicate levels")
		}
		previous = price
		if remaining.Sign() > 0 {
			filled := size
			if remaining.Cmp(size) < 0 {
				filled = remaining
			}
			value.Add(value, new(big.Rat).Mul(price, filled))
			remaining.Sub(remaining, filled)
			worst = price
		}
	}
	if remaining.Sign() > 0 {
		return nil, nil, nil, errors.New("insufficient Hyperliquid depth for the requested whole-unit size")
	}
	return worst, top, value, nil
}

func basisPoints(cost, notional *big.Rat) (int, bool) {
	ratio := new(big.Rat).Mul(new(big.Rat).Quo(cost, notional), big.NewRat(10_000, 1))
	rounded := new(big.Int).Neg(ratio.Num())
	rounded.Div(rounded, ratio.Denom()).Neg(rounded)
	if !rounded.IsInt64() || rounded.Int64() < -10_000 || rounded.Int64() > 10_000 {
		return 0, false
	}
	return int(rounded.Int64()), true
}

func decimal(value *big.Rat) string {
	return strings.TrimRight(strings.TrimRight(value.FloatString(8), "0"), ".")
}
