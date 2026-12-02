package tests

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestEquityRouteIBKRStockShort(t *testing.T) {
	binary := buildCommand(t, "equity-route")
	for _, tc := range []struct {
		name        string
		change      func(study, security, quote map[string]any)
		wantAction  string
		wantStatus  string
		wantFailure string
	}{
		{name: "stock_wins", wantAction: "STOCK_SHORT", wantStatus: "eligible"},
		{
			name: "perp_wins_when_borrow_is_costly",
			change: func(_, _, quote map[string]any) {
				quote["borrow"] = map[string]int{"base_bps": 60, "stress_bps": 80}
			},
			wantAction: "PERP_SHORT", wantStatus: "eligible",
		},
		{
			name: "borrow_unavailable",
			change: func(_, _, quote map[string]any) {
				quote["shortable_shares"] = 4
			},
			wantAction: "PERP_SHORT", wantStatus: "insufficient_stock_borrow",
		},
		{
			name: "account_mismatch",
			change: func(_, _, quote map[string]any) {
				quote["account_sha256"] = strings.Repeat("d", 64)
			},
			wantAction: "PERP_SHORT", wantStatus: "stock_short_account_mismatch",
		},
		{
			name: "insufficient_broker_collateral",
			change: func(study, _, _ map[string]any) {
				study["account"].(map[string]any)["stock_short"].(map[string]any)["available_funds_usd"] = "249.99"
			},
			wantAction: "PERP_SHORT", wantStatus: "insufficient_stock_short_funds",
		},
		{
			name: "insufficient_broker_stress_headroom",
			change: func(_, _, quote map[string]any) {
				quote["post_trade_excess_liquidity_usd"] = "40"
			},
			wantAction: "PERP_SHORT", wantStatus: "insufficient_stock_short_stress_headroom",
		},
		{
			name: "closed_entry_session",
			change: func(_, _, quote map[string]any) {
				quote["entry_session_until"] = "2026-10-05T14:35:00Z"
			},
			wantAction: "PERP_SHORT", wantStatus: "stock_short_entry_session_closed",
		},
		{
			name: "stale_stock_quote",
			change: func(_, _, quote map[string]any) {
				observation := quote["observation"].(map[string]any)
				observation["observed_at"], observation["available_at"] = "2026-10-05T14:33:59Z", "2026-10-05T14:34:00Z"
			},
			wantAction: "PERP_SHORT", wantStatus: "stale_observation",
		},
		{
			name: "disabled_policy",
			change: func(study, _, _ map[string]any) {
				study["policy"].(map[string]any)["allow_stock_short"] = false
			},
			wantAction: "PERP_SHORT", wantStatus: "stock_short_disabled",
		},
		{
			name: "held_spot_closes_instead",
			change: func(_, security, _ map[string]any) {
				security["held_spot"] = map[string]any{"market_id": "ibkr-4321", "notional_usd": "500"}
				spot := security["sizes"].([]any)[0].(map[string]any)["spot"].(map[string]any)
				spot["observation"].(map[string]any)["market_id"] = "ibkr-4321"
			},
			wantAction: "SPOT_CLOSE",
		},
		{
			name: "invalid_quantity_price_binding",
			change: func(_, _, quote map[string]any) {
				quote["limit_price_usd"] = "99.99"
			},
			wantFailure: "invalid stock short quote",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			study, theses := writeIBKRStockShortRouteStudy(t, tc.change)
			cmd := exec.CommandContext(t.Context(), binary, "--study", study, "--theses", theses)
			raw, err := cmd.CombinedOutput()
			if tc.wantFailure != "" {
				if err == nil || !strings.Contains(string(raw), tc.wantFailure) {
					t.Fatalf("equity-route = %s (%v), want %q", raw, err, tc.wantFailure)
				}
				return
			}
			if err != nil {
				t.Fatalf("equity-route = %s (%v)", raw, err)
			}
			type candidate struct {
				Action      string           `json:"action"`
				Status      string           `json:"status"`
				Leverage    *int             `json:"leverage"`
				Liquidation *json.RawMessage `json:"liquidation"`
				Stock       *struct {
					Broker   string `json:"broker"`
					ConID    int    `json:"conid"`
					Quantity int    `json:"quantity"`
					Limit    string `json:"limit_price_usd"`
					Rate     string `json:"annual_borrow_rate_pct"`
				} `json:"stock_short"`
			}
			result := decode[struct {
				Action     string      `json:"action"`
				Selected   *candidate  `json:"selected"`
				Baseline   *candidate  `json:"best_unlevered_candidate"`
				Candidates []candidate `json:"candidates"`
			}](t, raw)
			if result.Action != tc.wantAction || result.Selected == nil || result.Selected.Action != tc.wantAction {
				t.Fatalf("equity-route = %s, want selected %s", raw, tc.wantAction)
			}
			if result.Baseline != nil && result.Baseline.Action == "STOCK_SHORT" {
				t.Fatalf("stock short mislabeled the unlevered baseline: %s", raw)
			}
			var stock *candidate
			for i := range result.Candidates {
				if result.Candidates[i].Action == "STOCK_SHORT" {
					stock = &result.Candidates[i]
				}
			}
			if tc.wantStatus == "" {
				if stock != nil {
					t.Fatalf("unexpected stock short candidate: %s", raw)
				}
				return
			}
			if stock == nil || stock.Status != tc.wantStatus || stock.Leverage != nil ||
				stock.Liquidation != nil || stock.Stock == nil || stock.Stock.Broker != "ibkr" ||
				stock.Stock.ConID != 4321 || stock.Stock.Quantity != 5 || stock.Stock.Limit != "100" ||
				stock.Stock.Rate != "-0.25" {
				t.Fatalf("equity-route = %s, want explicit stock short with status %s", raw, tc.wantStatus)
			}
		})
	}
}

func writeIBKRStockShortRouteStudy(t *testing.T, change func(study, security, quote map[string]any)) (string, string) {
	t.Helper()
	study := decode[map[string]any](t, fixture(t, "valid-equity-route-study"))
	study["policy"].(map[string]any)["allow_stock_short"] = true
	study["account"].(map[string]any)["stock_short"] = map[string]any{
		"account_sha256": strings.Repeat("e", 64), "available_funds_usd": "300",
	}
	security := study["securities"].([]any)[0].(map[string]any)
	security["sizes"] = security["sizes"].([]any)[:1]
	quote := map[string]any{
		"observation": map[string]any{
			"observation_sha256": strings.Repeat("f", 64), "market_id": "ibkr-4321",
			"observed_at": "2026-10-05T14:34:52Z", "available_at": "2026-10-05T14:34:53Z",
		},
		"account_sha256": strings.Repeat("e", 64), "conid": 4321,
		"quantity": 5, "limit_price_usd": "100", "shortable_shares": 10,
		"annual_borrow_rate_pct": "-0.25", "entry_session_until": "2026-10-05T15:00:00Z",
		"execution":                   map[string]int{"base_bps": 10, "stress_bps": 20},
		"borrow":                      map[string]int{"base_bps": 0, "stress_bps": 5},
		"initial_margin_increase_usd": "250", "post_trade_excess_liquidity_usd": "100",
	}
	security["sizes"].([]any)[0].(map[string]any)["stock_short"] = quote
	if change != nil {
		change(study, security, quote)
	}
	theses := decode[map[string]any](t, fixture(t, "valid-equity-route-theses"))
	theses["theses"].([]any)[0].(map[string]any)["expected_price_return_bps"] = -250
	dir := t.TempDir()
	studyPath, thesisPath := filepath.Join(dir, "study.json"), filepath.Join(dir, "theses.json")
	studyRaw, err := json.Marshal(study)
	if err != nil {
		t.Fatal(err)
	}
	theses["study_sha256"] = fmt.Sprintf("%x", sha256.Sum256(studyRaw))
	thesisRaw, err := json.Marshal(theses)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(studyPath, studyRaw, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(thesisPath, thesisRaw, 0600); err != nil {
		t.Fatal(err)
	}
	return studyPath, thesisPath
}
