package contract

import (
	_ "embed"
	"time"
)

//go:embed portfolio-trade-risk.schema.json
var portfolioTradeRiskSchema []byte

var PortfolioTradeRiskOutput = compile(portfolioTradeRiskSchema, "#")

type historicalRiskMetrics struct {
	Volatility float64 `json:"annualized_volatility_pct"`
	Drawdown   float64 `json:"max_drawdown_pct"`
}

type PortfolioTradeRisk struct {
	Status   string                 `json:"status"`
	FromDate string                 `json:"from_date,omitempty"`
	ToDate   string                 `json:"to_date,omitempty"`
	Returns  int                    `json:"returns,omitempty"`
	Before   *historicalRiskMetrics `json:"before,omitempty"`
	After    *historicalRiskMetrics `json:"after,omitempty"`
	Symbols  []string               `json:"symbols,omitempty"`
}

func (risk PortfolioTradeRisk) MatchesBatch(batch Batch, portfolio Portfolio) bool {
	hasTrade := false
	symbols := make(map[string]bool)
	for _, position := range portfolio.Positions {
		symbols[position.Symbol] = true
	}
	for _, intent := range batch.Intents {
		if intent.Action != "HOLD" {
			hasTrade = true
			symbols[intent.Symbol] = true
		}
	}
	if hasTrade == (risk.Status == "no_proposed_trade") {
		return false
	}
	if risk.Status == "available" {
		from, fromErr := time.Parse(time.DateOnly, risk.FromDate)
		to, toErr := time.Parse(time.DateOnly, risk.ToDate)
		return fromErr == nil && toErr == nil && !to.After(batch.AsOf) &&
			to.Sub(from) >= time.Duration(risk.Returns)*24*time.Hour
	}
	for _, symbol := range risk.Symbols {
		if !symbols[symbol] {
			return false
		}
		delete(symbols, symbol)
	}
	return true
}
