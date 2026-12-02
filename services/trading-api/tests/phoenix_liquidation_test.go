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

type phoenixEstimate struct {
	Model            string `json:"model"`
	EntryPrice       string `json:"entry_price_usd"`
	MarkPrice        string `json:"mark_price_usd"`
	LiquidationPrice string `json:"estimated_liquidation_mark_usd"`
	Collateral       string `json:"posted_collateral_usdc"`
	StressCost       string `json:"stress_cost_usdc"`
	Distance         int    `json:"distance_from_mark_bps"`
}

type phoenixCandidate struct {
	Status      string           `json:"status"`
	Liquidation *phoenixEstimate `json:"liquidation"`
}

func TestEquityRoutePhoenixLiquidation(t *testing.T) {
	binary := buildCommand(t, "equity-route")
	for _, tc := range []struct {
		name        string
		markPrice   string
		priceTick   string
		funding     int
		maintenance int
		wantAction  string
		wantStatus  string
		want        *phoenixEstimate
	}{
		{
			name: "success", markPrice: "100", funding: 24, maintenance: 500,
			wantAction: "PERP_SHORT", wantStatus: "eligible",
			want: &phoenixEstimate{"phoenix_isolated_usdc_v1", "100", "100", "189.6", "500", "4.35", 8960},
		},
		{
			name: "funding_debit_moves_trigger_closer", markPrice: "100", funding: 74, maintenance: 500,
			wantAction: "PERP_SHORT", wantStatus: "eligible",
			want: &phoenixEstimate{"phoenix_isolated_usdc_v1", "100", "100", "189.15", "500", "6.85", 8915},
		},
		{
			name: "trigger_inside_upward_stress", markPrice: "174", funding: 24, maintenance: 500,
			wantAction: "NO_TRADE", wantStatus: "phoenix_liquidation_inside_stress",
			want: &phoenixEstimate{"phoenix_isolated_usdc_v1", "100", "174", "189.6", "500", "4.35", 896},
		},
		{
			name: "mark_past_trigger", markPrice: "190", funding: 24, maintenance: 500,
			wantAction: "NO_TRADE", wantStatus: "phoenix_liquidation_inside_stress",
			want: &phoenixEstimate{"phoenix_isolated_usdc_v1", "100", "190", "189.6", "500", "4.35", 0},
		},
		{
			name: "tick_floors_trigger_to_entry", markPrice: "100", priceTick: "100", funding: 24, maintenance: 500,
			wantAction: "NO_TRADE", wantStatus: "phoenix_liquidation_at_entry",
		},
		{
			name: "legacy", funding: 24, maintenance: 500,
			wantAction: "PERP_SHORT", wantStatus: "eligible",
		},
		{name: "inconsistent_maintenance", markPrice: "100", funding: 24, maintenance: 499},
		{name: "off_tick_mark", markPrice: "100.01", funding: 24, maintenance: 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			study, theses := writePhoenixLiquidationStudy(t, tc.markPrice, tc.priceTick, tc.funding, tc.maintenance)
			cmd := exec.CommandContext(t.Context(), binary, "--study", study, "--theses", theses)
			raw, err := cmd.CombinedOutput()
			if tc.wantAction == "" {
				if err == nil || !strings.Contains(string(raw), "invalid Phoenix liquidation inputs") {
					t.Fatalf("expected invalid Phoenix liquidation inputs, got %s (%v)", raw, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("equity-route = %s (%v)", raw, err)
			}
			result := decode[struct {
				Action     string             `json:"action"`
				Selected   *phoenixCandidate  `json:"selected"`
				Candidates []phoenixCandidate `json:"candidates"`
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

func writePhoenixLiquidationStudy(t *testing.T, markPrice, priceTick string, funding, maintenance int) (string, string) {
	t.Helper()
	study := decode[map[string]any](t, fixture(t, "valid-equity-route-study"))
	study["policy"].(map[string]any)["allow_leverage"] = false
	security := study["securities"].([]any)[0].(map[string]any)
	security["sizes"] = security["sizes"].([]any)[:1]
	perp := security["sizes"].([]any)[0].(map[string]any)["perp"].(map[string]any)
	perp["maintenance_margin_bps"] = maintenance
	perp["short"].(map[string]any)["funding"].(map[string]any)["stress_bps"] = funding
	if markPrice != "" {
		if priceTick == "" {
			priceTick = "0.05"
		}
		perp["phoenix_liquidation"] = map[string]any{
			"entry_price_usd": "100", "mark_price_usd": markPrice, "price_tick_usd": priceTick,
			"maintenance_factor_bps": 5000,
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
