package tests

import (
	"strings"
	"testing"
	"time"

	"tradingbot/trading-api/internal/hyperliquid_study"
)

func TestHyperliquidShortStudy(t *testing.T) {
	now := time.Date(2026, 12, 3, 18, 30, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		change    func(map[string]any, *hyperliquid_study.Snapshot)
		wantError string
	}{
		{name: "normalized_depth_and_fees"},
		{
			name: "stale_market",
			change: func(_ map[string]any, market *hyperliquid_study.Snapshot) {
				market.ObservedAt = now.Add(-time.Minute)
			},
			wantError: "stale, unavailable, or mismatched",
		},
		{
			name: "insufficient_bid_depth",
			change: func(_ map[string]any, market *hyperliquid_study.Snapshot) {
				market.Bids = market.Bids[:1]
			},
			wantError: "insufficient Hyperliquid depth",
		},
		{
			name: "external_session_ends_early",
			change: func(plan map[string]any, _ *hyperliquid_study.Snapshot) {
				plan["external_session_until"] = now.Add(30 * time.Minute)
			},
			wantError: "external trading session does not cover",
		},
		{
			name: "missing_all_in_fee_bound",
			change: func(plan map[string]any, _ *hyperliquid_study.Snapshot) {
				delete(plan, "taker_fee_bps")
			},
			wantError: "explicit all-in taker fee bound",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := decode[map[string]any](t, fixture(t, "valid-equity-route-study"))
			plan := map[string]any{
				"schema_version": "0.1", "symbol": "NVDA", "security_id": "fixture-nvda", "horizon_hours": 1,
				"quantity": 5, "external_session_until": now.Add(2 * time.Hour), "taker_fee_bps": "10",
				"corporate_action_window_clear": true, "market_stress_up_bps": 900, "market_stress_down_bps": 700,
				"execution_stress_bps": 25, "basis_stress_bps": 25, "funding_stress_bps": 25, "max_input_age_seconds": 30,
				"policy": base["policy"],
				"account": map[string]any{
					"source": "owner_supplied_phantom_account", "snapshot_id": "fixture-account", "snapshot_sha256": strings.Repeat("a", 64),
					"observed_at": now.Add(-2 * time.Second), "available_at": now.Add(-time.Second),
					"perp_collateral_usd": "800", "remaining_stress_budget_usd": "140", "has_open_perps": false, "has_pending_orders": false,
				},
			}
			market := hyperliquid_study.Snapshot{
				MarketID: "xyz:NVDA", ObservedAt: now.Add(-2 * time.Second), AvailableAt: now.Add(-time.Second), SHA256: strings.Repeat("b", 64),
				MarkUSD: "100", OracleUSD: "100", HourlyFunding: "-0.00005", MaxLeverage: 10, SizeDecimals: 3,
				Bids: []hyperliquid_study.Level{{PriceUSD: "101", Quantity: "2"}, {PriceUSD: "100", Quantity: "4"}},
				Asks: []hyperliquid_study.Level{{PriceUSD: "101.5", Quantity: "5"}},
			}
			if tc.change != nil {
				tc.change(plan, &market)
			}
			raw, err := hyperliquid_study.Normalize(encode(t, plan), market, now)
			if tc.wantError != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("study error = %v, want %q", err, tc.wantError)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			document := decode[map[string]any](t, raw)
			size := document["securities"].([]any)[0].(map[string]any)["sizes"].([]any)[0].(map[string]any)
			perp := size["perp"].(map[string]any)
			quote := perp["hyperliquid_liquidation"].(map[string]any)
			short := perp["short"].(map[string]any)
			cost := short["execution"].(map[string]any)
			funding := short["funding"].(map[string]any)
			if document["schema_version"] != "0.2" || size["notional_usd"] != "500" ||
				quote["entry_price_usd"] != "100" || quote["quantity"] != "5" ||
				cost["base_bps"] != float64(171) || cost["stress_bps"] != float64(171) ||
				funding["forecast_bps"] != float64(1) || funding["stress_bps"] != float64(25) {
				t.Fatalf("unexpected normalized study: %s", raw)
			}
		})
	}
}
