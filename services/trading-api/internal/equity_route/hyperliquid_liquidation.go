package equity_route

import "math/big"

type hyperliquidLiquidationInput struct {
	EntryPrice   amount `json:"entry_price_usd"`
	MarkPrice    amount `json:"mark_price_usd"`
	Quantity     amount `json:"quantity"`
	SizeDecimals int    `json:"size_decimals"`
}

type LiquidationEstimate struct {
	Model                    string   `json:"model"`
	EntryPriceUSD            string   `json:"entry_price_usd"`
	MarkPriceUSD             string   `json:"mark_price_usd"`
	Quantity                 string   `json:"quantity"`
	SizeDecimals             int      `json:"size_decimals"`
	EstimatedLiquidationMark string   `json:"estimated_liquidation_mark_usd"`
	PostedCollateralUSDC     string   `json:"posted_collateral_usdc"`
	StressCostUSDC           string   `json:"stress_cost_usdc"`
	DistanceFromMarkBPS      *big.Int `json:"distance_from_mark_bps"`
}

func (q perpQuote) validHyperliquidLiquidation(notional *big.Rat) bool {
	p := q.HyperliquidLiquidation
	return q.Short != nil && q.Long == nil && (q.MarginMode == "isolated" || q.MarginMode == "strict_isolated") &&
		p.EntryPrice.Sign() > 0 && p.MarkPrice.Sign() > 0 && p.Quantity.IsInt() &&
		p.Quantity.Sign() > 0 && p.Quantity.Cmp(big.NewRat(1_000_000, 1)) <= 0 &&
		new(big.Rat).Mul(p.EntryPrice.Rat, p.Quantity.Rat).Cmp(notional) == 0 &&
		q.MaxLeverage < 50 && q.Maintenance == (5_000+q.MaxLeverage-1)/q.MaxLeverage
}

func (q perpQuote) estimateShortLiquidation(notional *big.Rat, leverage, stressCost, stressMove int) (*LiquidationEstimate, string) {
	p := q.HyperliquidLiquidation
	quantity := p.Quantity.Rat
	// Opening isolated margin is based on mark. Use the smaller of mark and
	// quoted entry so the estimate does not overstate the modeled collateral.
	price := p.MarkPrice.Rat
	if p.EntryPrice.Cmp(price) < 0 {
		price = p.EntryPrice.Rat
	}
	collateral := new(big.Rat).Mul(quantity, price)
	collateral.Quo(collateral, big.NewRat(int64(leverage), 1))
	cost := atBPS(notional, stressCost)
	netCollateral := new(big.Rat).Sub(collateral, cost)

	// A single Hyperliquid tier has maintenance rate 1/(2*maxLeverage).
	// At liquidation, collateral + quantity*(entry-mark) == quantity*mark*rate.
	divisor := int64(2 * q.MaxLeverage)
	onePlusMaintenance := big.NewRat(divisor+1, divisor)
	perUnitCollateral := new(big.Rat).Quo(netCollateral, quantity)
	trigger := new(big.Rat).Add(p.EntryPrice.Rat, perUnitCollateral)
	trigger.Quo(trigger, onePlusMaintenance)
	if trigger.Cmp(p.EntryPrice.Rat) <= 0 {
		return nil, "hyperliquid_liquidation_at_entry"
	}
	distance := new(big.Int)
	if trigger.Cmp(p.MarkPrice.Rat) > 0 {
		move := new(big.Rat).Sub(trigger, p.MarkPrice.Rat)
		move.Quo(move, p.MarkPrice.Rat).Mul(move, big.NewRat(bpsScale, 1))
		distance.Div(move.Num(), move.Denom())
	}
	status := ""
	if trigger.Cmp(atBPS(p.MarkPrice.Rat, bpsScale+stressMove)) <= 0 {
		status = "hyperliquid_liquidation_inside_stress"
	}
	return &LiquidationEstimate{
		Model:                    "hyperliquid_isolated_usdc_v1",
		EntryPriceUSD:            *usd(p.EntryPrice.Rat, false),
		MarkPriceUSD:             *usd(p.MarkPrice.Rat, false),
		Quantity:                 quantity.Num().String(),
		SizeDecimals:             p.SizeDecimals,
		EstimatedLiquidationMark: *usd(trigger, false),
		PostedCollateralUSDC:     *usd(collateral, false),
		StressCostUSDC:           *usd(cost, true),
		DistanceFromMarkBPS:      distance,
	}, status
}
