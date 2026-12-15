package tests

import (
	"testing"
	"time"

	"tradingbot/trading-api/internal/accounts"
	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/paper_risk"
	"tradingbot/trading-api/internal/paper_sim"
)

func TestPaperBuyBoundedByAvailableCash(t *testing.T) {
	const amount = "898"
	now := time.Now().UTC()
	instrument := buyOrder().Instrument
	account := accounts.Account{ID: accountID, Version: 1, CashUSD: "1000", ReservedCashUSD: "100"}
	intent := paper_sim.Intent{AccountID: accountID, SnapshotVersion: account.Version, Side: "BUY",
		Instrument: instrument, QuantityRaw: "9", GrossLimitUSD: amount, MaxFeeUSD: "2",
		DecidedAt: now, ExpiresAt: now.Add(time.Minute)}
	marks := []paper_risk.Mark{{Instrument: instrument, PriceUSD: "100", At: now, AvailableAt: now}}
	wire := object{
		"policy_version": "balance-only-v1", "min_free_cash_usd": "0", "max_position_bps": 10000,
		"max_group_bps": 10000, "max_gross_bps": 10000, "max_fee_bps": 30, "max_mark_age_seconds": 60,
		"instruments": []paper_risk.InstrumentRule{{Instrument: instrument, Symbol: "NVDA", Group: "tech"}},
	}
	var policy paper_risk.Policy
	if err := contract.Decode(encode(t, wire), contract.PaperRiskPolicy, &policy); err != nil {
		t.Fatalf("balance-only policy rejected: %v", err)
	}
	if err := paper_risk.CheckOrder(account, intent, policy, marks, now, nil, nil); err != nil {
		t.Fatalf("exactly funded buy rejected: %v", err)
	}
	t.Run("insufficient_funds_with_fee_and_reservations", func(t *testing.T) {
		tooLarge := intent
		tooLarge.GrossLimitUSD = "898.00000001"
		assertPaperRiskRefusal(t, paper_risk.CheckOrder(account, tooLarge, policy, marks, now, nil, nil), accounts.RiskMinimumFreeCash)
	})
	t.Run("legacy_explicit_per_order_limit", func(t *testing.T) {
		capped := policy
		capped.MaxOrderUSD = "120"
		assertPaperRiskRefusal(t, paper_risk.CheckOrder(account, intent, capped, marks, now, nil, nil), accounts.RiskOrderNotional)
	})
	t.Run("explicit_concentration_limit", func(t *testing.T) {
		capped := policy
		capped.MaxPositionBPS = 5000
		assertPaperRiskRefusal(t, paper_risk.CheckOrder(account, intent, capped, marks, now, nil, nil), accounts.RiskInstrumentConcentration)
	})
}

func assertPaperRiskRefusal(t *testing.T, err error, want accounts.RiskRefusalReason) {
	t.Helper()
	if code, ok := paper_risk.RefusalReason(err); !ok || code != want {
		t.Fatalf("paper risk refusal = %q (%v), want %q", code, err, want)
	}
}
