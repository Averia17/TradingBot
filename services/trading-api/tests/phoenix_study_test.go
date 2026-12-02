package tests

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"time"

	"tradingbot/trading-api/internal/equity_route"
	"tradingbot/trading-api/internal/phoenix_study"
)

func TestPhoenixStudy(t *testing.T) {
	market, err := startPhoenixMarket(t, nil).Fetch(t.Context(), "NVDA")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	t.Run("success", func(t *testing.T) {
		plan := phoenixOwnerPlan(t, now)
		rawPlan := encode(t, plan)
		symbol, err := phoenix_study.MarketSymbol(rawPlan)
		if err != nil || symbol != "NVDA" {
			t.Fatalf("plan symbol = %q (%v)", symbol, err)
		}
		raw, err := phoenix_study.Normalize(rawPlan, market, now)
		if err != nil {
			t.Fatal(err)
		}
		study, err := equity_route.LoadStudy(raw)
		if err != nil {
			t.Fatal(err)
		}
		provenance := study.PhoenixInputs
		if study.Source != "observed_market" || study.InputSHA256 == "" || provenance == nil ||
			provenance.AccountSource != "owner_supplied_phoenix_account" ||
			provenance.AccountSnapshotSHA256 != strings.Repeat("a", 64) ||
			provenance.MarketObservationSHA256 != market.SHA256 ||
			!provenance.AccountObservedAt.Equal(now.Add(-2*time.Second)) {
			t.Fatalf("missing source binding: %s", raw)
		}
		theses := decode[map[string]any](t, fixture(t, "valid-equity-route-theses"))
		theses["source_mode"] = "observed_market"
		theses["study_sha256"] = fmt.Sprintf("%x", sha256.Sum256(raw))
		theses["theses"].([]any)[0].(map[string]any)["expected_price_return_bps"] = -350
		decision, err := study.Decide(encode(t, theses))
		if err != nil {
			t.Fatal(err)
		}
		selected := decision.Selected
		if selected == nil || selected.Action != "PERP_SHORT" ||
			selected.NotionalUSD != "1070.43115998" || selected.ObservationSHA256 != market.SHA256 ||
			selected.Liquidation == nil || selected.Liquidation.EntryPriceUSD != "152.91873714" ||
			selected.Liquidation.MarkPriceUSD != "152.92" ||
			selected.ExecutionCostBPS == nil || *selected.ExecutionCostBPS != 10 ||
			selected.BasisCostBPS == nil || *selected.BasisCostBPS != 6 ||
			selected.CappedFundingCostBPS == nil || *selected.CappedFundingCostBPS != 0 {
			t.Fatalf("unexpected route for observed depth: %+v", decision)
		}
		if selected.Liquidation.StressCostUSDC != "13.59447574" {
			t.Fatalf("unexpected stressed cost: %+v", selected.Liquidation)
		}
	})
	t.Run("depth_outside_tick_grid", func(t *testing.T) {
		client := startPhoenixMarket(t, func(bodies map[string]string) {
			bodies[phoenixBookPath] = strings.Replace(bodies[phoenixBookPath], "152.92", "152.921", 1)
		})
		observation, err := client.Fetch(t.Context(), "NVDA")
		if err != nil {
			t.Fatal(err)
		}
		cutoff := time.Now().UTC()
		if _, err := phoenix_study.Normalize(encode(t, phoenixOwnerPlan(t, cutoff)), observation, cutoff); err == nil ||
			!strings.Contains(err.Error(), "outside its price or quantity grid") {
			t.Fatalf("Normalize error = %v, want invalid trading grid", err)
		}
	})
	for _, tc := range []struct {
		name string
		edit func(map[string]any)
		want string
	}{
		{
			"insufficient_depth",
			func(p map[string]any) { p["quantity"] = 60 },
			"insufficient Phoenix depth",
		},
		{
			"session_does_not_cover_horizon",
			func(p map[string]any) { p["horizon_hours"] = 10 },
			"session does not cover",
		},
		{
			"account_is_stale",
			func(p map[string]any) { p["account"].(map[string]any)["observed_at"] = now.Add(-time.Hour) },
			"account snapshot is stale",
		},
		{
			"synthetic_account_source",
			func(p map[string]any) { p["account"].(map[string]any)["source"] = "synthetic_fixture" },
			"owner-supplied account snapshot",
		},
		{
			"missing_account_state",
			func(p map[string]any) { delete(p["account"].(map[string]any), "has_pending_orders") },
			"owner-supplied account snapshot",
		},
		{
			"invalid_symbol",
			func(p map[string]any) { p["symbol"] = "../NVDA" },
			"invalid Phoenix research plan",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := phoenixOwnerPlan(t, now)
			tc.edit(plan)
			out, err := phoenix_study.Normalize(encode(t, plan), market, now)
			if len(out) != 0 || err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Normalize output = %s (%v), want no study and %q", out, err, tc.want)
			}
		})
	}
}

func phoenixOwnerPlan(t *testing.T, now time.Time) map[string]any {
	t.Helper()
	base := decode[map[string]any](t, fixture(t, "valid-equity-route-study"))
	policy := base["policy"].(map[string]any)
	policy["allow_leverage"] = false
	policy["max_perp_capital_at_risk_usd"] = "1500"
	return map[string]any{
		"schema_version": "0.1", "symbol": "NVDA", "security_id": "fixture-nvda",
		"horizon_hours": 4, "quantity": 7, "corporate_action_window_clear": true,
		"market_stress_up_bps": 900, "market_stress_down_bps": 700,
		"execution_stress_bps": 20, "basis_stress_bps": 20, "funding_stress_bps": 30,
		"max_input_age_seconds": 30, "policy": policy,
		"account": map[string]any{
			"source": "owner_supplied_phoenix_account", "snapshot_id": "phoenix-fixture-account",
			"snapshot_sha256": strings.Repeat("a", 64),
			"observed_at":     now.Add(-2 * time.Second), "available_at": now.Add(-time.Second),
			"perp_collateral_usd": "1500", "remaining_stress_budget_usd": "140",
			"has_open_perps": false, "has_pending_orders": false,
		},
	}
}
