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

type hyperliquidEstimate struct {
	Model            string `json:"model"`
	EntryPrice       string `json:"entry_price_usd"`
	MarkPrice        string `json:"mark_price_usd"`
	LiquidationPrice string `json:"estimated_liquidation_mark_usd"`
	Collateral       string `json:"posted_collateral_usdc"`
	StressCost       string `json:"stress_cost_usdc"`
	Distance         int    `json:"distance_from_mark_bps"`
}

type hyperliquidCandidate struct {
	Status      string               `json:"status"`
	Liquidation *hyperliquidEstimate `json:"liquidation"`
}

func TestEquityRouteHyperliquidLiquidation(t *testing.T) {
	binary := buildCommand(t, "equity-route")
	for _, tc := range []struct {
		name        string
		markPrice   string
		quantity    string
		funding     int
		maintenance int
		wantAction  string
		wantStatus  string
		want        *hyperliquidEstimate
	}{
		{
			name: "success", markPrice: "100", funding: 24, maintenance: 500,
			wantAction: "PERP_SHORT", wantStatus: "eligible",
			want: &hyperliquidEstimate{"hyperliquid_isolated_usdc_v1", "100", "100", "189.64761904", "500", "4.35", 8964},
		},
		{
			name: "funding_debit_moves_trigger_closer", markPrice: "100", funding: 74, maintenance: 500,
			wantAction: "PERP_SHORT", wantStatus: "eligible",
			want: &hyperliquidEstimate{"hyperliquid_isolated_usdc_v1", "100", "100", "189.17142857", "500", "6.85", 8917},
		},
		{
			name: "trigger_inside_upward_stress", markPrice: "174", funding: 24, maintenance: 500,
			wantAction: "NO_TRADE", wantStatus: "hyperliquid_liquidation_inside_stress",
			want: &hyperliquidEstimate{"hyperliquid_isolated_usdc_v1", "100", "174", "189.64761904", "500", "4.35", 899},
		},
		{
			name: "mark_past_trigger", markPrice: "190", funding: 24, maintenance: 500,
			wantAction: "NO_TRADE", wantStatus: "hyperliquid_liquidation_inside_stress",
			want: &hyperliquidEstimate{"hyperliquid_isolated_usdc_v1", "100", "190", "189.64761904", "500", "4.35", 0},
		},

		{
			name: "legacy", funding: 24, maintenance: 500,
			wantAction: "PERP_SHORT", wantStatus: "eligible",
		},
		{name: "inconsistent_maintenance", markPrice: "100", funding: 24, maintenance: 499},
		{name: "notional_quantity_mismatch", markPrice: "100", quantity: "6", funding: 24, maintenance: 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			study, theses := writeHyperliquidLiquidationStudy(t, tc.markPrice, tc.quantity, tc.funding, tc.maintenance)
			cmd := exec.CommandContext(t.Context(), binary, "--study", study, "--theses", theses)
			raw, err := cmd.CombinedOutput()
			if tc.wantAction == "" {
				if err == nil || !strings.Contains(string(raw), "invalid Hyperliquid liquidation inputs") {
					t.Fatalf("expected invalid Hyperliquid liquidation inputs, got %s (%v)", raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("equity-route = %s (%v)", raw, err)
			}
			result := decode[struct {
				Action     string                 `json:"action"`
				Selected   *hyperliquidCandidate  `json:"selected"`
				Candidates []hyperliquidCandidate `json:"candidates"`
			}](t, raw)
			if result.Action != tc.wantAction || len(result.Candidates) != 1 {
				t.Fatalf("result = %s, want %s and one candidate", raw, tc.wantAction)
			}
			candidate := result.Candidates[0]
			if (tc.wantAction == "PERP_SHORT") != (result.Selected != nil) {
				t.Fatalf("selection does not agree with the route action: %s", raw)
			}
			if result.Selected != nil {
				candidate = *result.Selected
			}
			if candidate.Status != tc.wantStatus ||
				(tc.want == nil && candidate.Liquidation != nil) ||
				(tc.want != nil && (candidate.Liquidation == nil || *candidate.Liquidation != *tc.want)) {
				t.Fatalf("candidate = %s, want status %s and estimate %+v", raw, tc.wantStatus, tc.want)
			}
		})
	}
}

func writeHyperliquidLiquidationStudy(t *testing.T, markPrice, quantity string, funding, maintenance int) (string, string) {
	t.Helper()
	study := decode[map[string]any](t, fixture(t, "valid-equity-route-study"))
	study["policy"].(map[string]any)["allow_leverage"] = false
	security := study["securities"].([]any)[0].(map[string]any)
	security["sizes"] = security["sizes"].([]any)[:1]
	perp := security["sizes"].([]any)[0].(map[string]any)["perp"].(map[string]any)
	perp["maintenance_margin_bps"] = maintenance
	perp["short"].(map[string]any)["funding"].(map[string]any)["stress_bps"] = funding
	if markPrice != "" {
		if quantity == "" {
			quantity = "5"
		}
		study["schema_version"] = "0.2"
		study["source_mode"] = "observed_market"
		study["normalization_input_sha256"] = strings.Repeat("c", 64)
		security["sizes"].([]any)[0].(map[string]any)["spot"] = nil
		perp["long"] = nil
		observed := perp["observation"].(map[string]any)
		observed["market_id"] = "xyz:NVDA"
		study["hyperliquid_inputs"] = map[string]any{
			"market_observation_sha256": observed["observation_sha256"], "market_observed_at": observed["observed_at"],
			"market_available_at": observed["available_at"], "account_source": "owner_supplied_phantom_account",
			"account_snapshot_sha256": strings.Repeat("d", 64), "account_observed_at": observed["observed_at"],
		}
		perp["hyperliquid_liquidation"] = map[string]any{
			"entry_price_usd": "100", "mark_price_usd": markPrice, "quantity": quantity, "size_decimals": 3,
		}
	}
	theses := decode[map[string]any](t, fixture(t, "valid-equity-route-theses"))
	theses["theses"].([]any)[0].(map[string]any)["expected_price_return_bps"] = -250
	dir := t.TempDir()
	studyPath, thesisPath := filepath.Join(dir, "study.json"), filepath.Join(dir, "theses.json")
	studyRaw, err := json.Marshal(study)
	if err != nil {
		t.Fatal(err)
	}
	theses["source_mode"] = study["source_mode"]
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
