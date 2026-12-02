package equity_route

import "math/big"

type phoenixLiquidationInput struct {
	EntryPrice        amount `json:"entry_price_usd"`
	MarkPrice         amount `json:"mark_price_usd"`
	PriceTick         amount `json:"price_tick_usd"`
	MaintenanceFactor int    `json:"maintenance_factor_bps"`
}

type LiquidationEstimate struct {
	Model                    string   `json:"model"`
	EntryPriceUSD            string   `json:"entry_price_usd"`
	MarkPriceUSD             string   `json:"mark_price_usd"`
	EstimatedLiquidationMark string   `json:"estimated_liquidation_mark_usd"`
	PostedCollateralUSDC     string   `json:"posted_collateral_usdc"`
	StressCostUSDC           string   `json:"stress_cost_usdc"`
	DistanceFromMarkBPS      *big.Int `json:"distance_from_mark_bps"`
}

func (q perpQuote) validPhoenixLiquidation() bool {
	p := q.PhoenixLiquidation
	return q.Short != nil && (q.MarginMode == "isolated" || q.MarginMode == "strict_isolated") &&
		p.EntryPrice.Sign() > 0 && p.MarkPrice.Sign() > 0 && p.PriceTick.Sign() > 0 &&
		new(big.Rat).Quo(p.MarkPrice.Rat, p.PriceTick.Rat).IsInt() &&
		q.Maintenance == (p.MaintenanceFactor+q.MaxLeverage-1)/q.MaxLeverage
}

func (q perpQuote) estimateShortLiquidation(notional *big.Rat, leverage, stressCost, stressMove int) (*LiquidationEstimate, string) {
	p := q.PhoenixLiquidation
	quantity := new(big.Rat).Quo(notional, p.EntryPrice.Rat)
	collateral := new(big.Rat).Quo(notional, big.NewRat(int64(leverage), 1))
	cost := atBPS(notional, stressCost)
	netCollateral := new(big.Rat).Sub(collateral, cost)

	// Solve collateral + quantity*(entry-mark) == mark*quantity*maintenance.
	// Phoenix's maintenance factor applies to the venue tier's initial margin.
	maintenanceDivisor := int64(bpsScale * q.MaxLeverage)
	onePlusMaintenance := big.NewRat(maintenanceDivisor+int64(p.MaintenanceFactor), maintenanceDivisor)
	perUnitCollateral := new(big.Rat).Quo(netCollateral, quantity)
	trigger := new(big.Rat).Add(p.EntryPrice.Rat, perUnitCollateral)
	trigger.Quo(trigger, onePlusMaintenance)

	// Round toward the current mark on the short's adverse path.
	ticks := new(big.Rat).Quo(trigger, p.PriceTick.Rat)
	tickCount := new(big.Int).Div(ticks.Num(), ticks.Denom())
	trigger.Mul(new(big.Rat).SetInt(tickCount), p.PriceTick.Rat)
	if trigger.Cmp(p.EntryPrice.Rat) <= 0 {
		// The static equation models a loss, so it cannot estimate this boundary.
		return nil, "phoenix_liquidation_at_entry"
	}
	distance := new(big.Int)
	if trigger.Cmp(p.MarkPrice.Rat) > 0 {
		move := new(big.Rat).Sub(trigger, p.MarkPrice.Rat)
		move.Quo(move, p.MarkPrice.Rat)
		move.Mul(move, big.NewRat(bpsScale, 1))
		distance.Div(move.Num(), move.Denom())
	}
	status := ""
	if trigger.Cmp(atBPS(p.MarkPrice.Rat, bpsScale+stressMove)) <= 0 {
		status = "phoenix_liquidation_inside_stress"
	}
	return &LiquidationEstimate{
		Model:                    "phoenix_isolated_usdc_v1",
		EntryPriceUSD:            *usd(p.EntryPrice.Rat, false),
		MarkPriceUSD:             *usd(p.MarkPrice.Rat, false),
		EstimatedLiquidationMark: *usd(trigger, false),
		PostedCollateralUSDC:     *usd(collateral, false),
		StressCostUSDC:           *usd(cost, true),
		DistanceFromMarkBPS:      distance,
	}, status
}
