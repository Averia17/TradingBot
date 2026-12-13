package jupiter_autotrade

import (
	"math/big"

	"tradingbot/venue-quotes/internal/quotes"
)

type shadowAttribution struct {
	Status              string `json:"status"`
	StockMovementUSD    string `json:"stock_movement_usd,omitempty"`
	QuotedTradePnLUSD   string `json:"quoted_trade_pnl_usd,omitempty"`
	TokenAndTradingUSD  string `json:"token_and_execution_difference_usd,omitempty"`
	TokenBasisChangeUSD string `json:"token_basis_change_usd,omitempty"`
	ExecutionDragUSD    string `json:"quoted_execution_drag_usd,omitempty"`
}

func attributeShadowTrade(buy, sell *quotes.Observation, start, end *shadowReferenceMark) *shadowAttribution {
	result := &shadowAttribution{Status: "reference_unavailable"}
	if start == nil || end == nil || start.Status != "available" || end.Status != "available" ||
		start.Scale == nil || end.Scale == nil || start.Stock == nil || end.Stock == nil || start.USDCUSD == nil || end.USDCUSD == nil {
		return result
	}
	if start.Scale.Multiplier != end.Scale.Multiplier {
		result.Status = "multiplier_changed"
		return result
	}
	if buy.OutAmount != sell.InAmount || buy.OutputMint != sell.InputMint {
		return result
	}
	raw, validRaw := quotes.PositiveAmount(buy.OutAmount)
	multiplier, validMultiplier := new(big.Rat).SetString(start.Scale.Multiplier)
	startStock, validStartStock := parseResearchPrice(start.Stock.PriceUSD)
	endStock, validEndStock := parseResearchPrice(end.Stock.PriceUSD)
	startFX, validStartFX := parseResearchPrice(start.USDCUSD.USDPrice)
	endFX, validEndFX := parseResearchPrice(end.USDCUSD.USDPrice)
	if !validRaw || !validMultiplier || multiplier.Sign() <= 0 ||
		!validStartStock || !validEndStock || !validStartFX || !validEndFX {
		return result
	}
	quantity := researchRawUnits(raw, 0)
	shareQuantity := new(big.Rat).Mul(quantity, multiplier)
	shareQuantity.Quo(shareQuantity, big.NewRat(100_000_000, 1))
	stockMove := new(big.Rat).Mul(new(big.Rat).Sub(endStock, startStock), shareQuantity)
	paid := shadowQuoteValue(buy, startFX, quantity)
	received := shadowQuoteValue(sell, endFX, quantity)
	if paid == nil || received == nil {
		return result
	}
	pnl := new(big.Rat).Sub(received, paid)
	combined := new(big.Rat).Sub(pnl, stockMove)
	result.Status = "midpoint_unavailable"
	result.StockMovementUSD = stockMove.FloatString(8)
	result.QuotedTradePnLUSD = pnl.FloatString(8)
	result.TokenAndTradingUSD = combined.FloatString(8)
	if start.Opposite == nil || end.Opposite == nil {
		return result
	}
	entryBid := shadowQuoteValue(start.Opposite, startFX, quantity)
	exitAsk := shadowQuoteValue(end.Opposite, endFX, quantity)
	if entryBid == nil || exitAsk == nil || entryBid.Cmp(paid) > 0 || received.Cmp(exitAsk) > 0 {
		return result
	}
	two := big.NewRat(2, 1)
	startMid := new(big.Rat).Quo(new(big.Rat).Add(paid, entryBid), two)
	endMid := new(big.Rat).Quo(new(big.Rat).Add(received, exitAsk), two)
	midMove := new(big.Rat).Sub(endMid, startMid)
	result.Status = "available"
	result.TokenBasisChangeUSD = new(big.Rat).Sub(midMove, stockMove).FloatString(8)
	result.ExecutionDragUSD = new(big.Rat).Sub(midMove, pnl).FloatString(8)
	return result
}

// Value the same raw token quantity on either side of the indicative market.
func shadowQuoteValue(quote *quotes.Observation, fx, targetRaw *big.Rat) *big.Rat {
	cashRaw, tokenRaw := shadowAmounts(quote)
	cash, validCash := quotes.PositiveAmount(cashRaw)
	token, validToken := quotes.PositiveAmount(tokenRaw)
	if !validCash || !validToken {
		return nil
	}
	value := researchRawUnits(cash, 6)
	value.Mul(value, fx).Mul(value, targetRaw)
	return value.Quo(value, researchRawUnits(token, 0))
}
