package equity_route

import (
	"math/big"
	"time"
)

type stockShortAccount struct {
	AccountSHA256  string `json:"account_sha256"`
	AvailableFunds amount `json:"available_funds_usd"`
}

type stockShortQuote struct {
	Observation           observation `json:"observation"`
	AccountSHA256         string      `json:"account_sha256"`
	ConID                 int32       `json:"conid"`
	Quantity              int         `json:"quantity"`
	LimitPrice            amount      `json:"limit_price_usd"`
	ShortableShares       int64       `json:"shortable_shares"`
	AnnualBorrowRatePct   string      `json:"annual_borrow_rate_pct"`
	EntrySessionUntil     time.Time   `json:"entry_session_until"`
	Execution             costs       `json:"execution"`
	Borrow                costs       `json:"borrow"`
	InitialMarginIncrease amount      `json:"initial_margin_increase_usd"`
	PostTradeExcess       amount      `json:"post_trade_excess_liquidity_usd"`
}

type StockShortEstimate struct {
	Broker                 string    `json:"broker"`
	AccountSHA256          string    `json:"account_sha256"`
	ConID                  int32     `json:"conid"`
	Quantity               int       `json:"quantity"`
	LimitPriceUSD          string    `json:"limit_price_usd"`
	ShortableShares        int64     `json:"shortable_shares"`
	AnnualBorrowRatePct    string    `json:"annual_borrow_rate_pct"`
	EntrySessionUntil      time.Time `json:"entry_session_until"`
	InitialMarginIncrease  string    `json:"initial_margin_increase_usd"`
	PostTradeExcess        string    `json:"post_trade_excess_liquidity_usd"`
	EstimatedBorrowCostBPS int       `json:"estimated_borrow_cost_bps"`
	StressBorrowCostBPS    int       `json:"stress_borrow_cost_bps"`
}

const stockShortAction = "STOCK_SHORT"

func (q stockShortQuote) valid(notional *big.Rat) bool {
	return q.Observation.valid() && !q.EntrySessionUntil.IsZero() &&
		q.LimitPrice.Sign() > 0 && q.PostTradeExcess.Sign() > 0 &&
		q.Execution.Stress >= q.Execution.Base && q.Borrow.Stress >= q.Borrow.Base &&
		new(big.Rat).Mul(q.LimitPrice.Rat, big.NewRat(int64(q.Quantity), 1)).Cmp(notional) == 0
}

func (s Study) openStockShort(sec security, size size, thesis Thesis, stress int) Candidate {
	c := newCandidate(sec, size, stockShortAction, 0)
	q := size.StockShort
	c.StockShort = &StockShortEstimate{
		Broker: "ibkr", AccountSHA256: q.AccountSHA256, ConID: q.ConID, Quantity: q.Quantity,
		LimitPriceUSD: *usd(q.LimitPrice.Rat, false), ShortableShares: q.ShortableShares,
		AnnualBorrowRatePct: q.AnnualBorrowRatePct, EntrySessionUntil: q.EntrySessionUntil,
		InitialMarginIncrease:  *usd(q.InitialMarginIncrease.Rat, true),
		PostTradeExcess:        *usd(q.PostTradeExcess.Rat, false),
		EstimatedBorrowCostBPS: q.Borrow.Base, StressBorrowCostBPS: q.Borrow.Stress,
	}
	if status := s.observe(&c, q.Observation); status != "" {
		return c.rejected(status)
	}
	account := s.Account.StockShort
	switch {
	case !s.Policy.AllowStockShort:
		return c.rejected("stock_short_disabled")
	case account == nil || account.AccountSHA256 != q.AccountSHA256:
		return c.rejected("stock_short_account_mismatch")
	case !q.EntrySessionUntil.After(s.AsOf):
		return c.rejected("stock_short_entry_session_closed")
	case int64(q.Quantity) > q.ShortableShares:
		return c.rejected("insufficient_stock_borrow")
	}
	loss := atBPS(c.notional, stress+q.Execution.Stress+q.Borrow.Stress)
	headroom := new(big.Rat).Sub(q.PostTradeExcess.Rat, loss)
	c.ExecutionCostBPS = &q.Execution.Base
	s.value(&c, thesis, -thesis.ExpectedReturn-q.Execution.Base-q.Borrow.Base, loss)
	c.RequiredCapitalUSD = usd(q.InitialMarginIncrease.Rat, true)
	c.MarginHeadroomUSD = usd(headroom, false)
	switch {
	case c.notional.Cmp(s.Policy.MaxNotional.Rat) > 0 || loss.Cmp(s.Account.RemainingStressBudget.Rat) > 0:
		return c.rejected("position_risk_limit")
	case q.InitialMarginIncrease.Cmp(account.AvailableFunds.Rat) > 0:
		return c.rejected("insufficient_stock_short_funds")
	case headroom.Sign() <= 0:
		return c.rejected("insufficient_stock_short_stress_headroom")
	default:
		return c
	}
}
