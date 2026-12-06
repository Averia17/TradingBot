package tests

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tradingbot/short-execution/internal/execution"
)

func TestHyperliquidIntentRejectsStaleSignal(t *testing.T) {
	raw := testShortSignal(t, time.Now().UTC().Add(-6*time.Minute))
	output, err := runShortIntent(t, raw)
	if err == nil || !strings.Contains(string(output), "stale or invalid Hyperliquid research observation") {
		t.Fatalf("intent did not reject stale research (%v): %s", err, output)
	}
}

func testIntentFromSignal(t *testing.T) execution.Intent {
	t.Helper()
	raw := testShortSignal(t, time.Now().UTC().Add(-time.Second))
	output, err := runShortIntent(t, raw)
	if err != nil {
		t.Fatalf("intent did not accept live Hyperliquid recommendation (%v): %s", err, output)
	}
	intent := decodeShortHTTP[execution.Intent](t, output)
	if intent.Venue != "hyperliquid" || intent.MarketID != "xyz:NVDA" || intent.Action != execution.OpenShort ||
		intent.ResearchSHA256 != execution.Digest(raw) || intent.Quantity != "1" || intent.Leverage != 1 {
		t.Fatalf("unexpected live intent: %+v", intent)
	}
	return intent
}

func testShortSignal(t *testing.T, observed time.Time) []byte {
	t.Helper()
	hash := strings.Repeat("a", 64)
	return shortJSON(t, map[string]any{
		"route_action": "PERP_SHORT",
		"short_signal": map[string]any{
			"schema_version": "0.2", "execution_mode": "research", "source_mode": "observed_market",
			"action": "OPEN_SHORT", "symbol": "NVDA", "market_id": "xyz:NVDA",
			"notional_usd": "152.9", "leverage": 1, "as_of": observed, "review_in_hours": 6,
			"expected_price_return_bps": -250, "conservative_net_return_bps": 150, "observation_sha256": hash,
			"liquidation": map[string]any{
				"model": "hyperliquid_isolated_usdc_v1", "entry_price_usd": "152.9", "quantity": "1",
			},
			"hyperliquid_inputs": map[string]any{
				"market_observation_sha256": hash, "market_observed_at": observed, "market_available_at": observed,
			},
		},
	})
}

func runShortIntent(t *testing.T, raw []byte) ([]byte, error) {
	t.Helper()
	filename := filepath.Join(t.TempDir(), "signal.json")
	if err := os.WriteFile(filename, raw, 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "run", "-mod=readonly", "./cmd/short-execution",
		"intent", "--signal", filename, "--id", "intent-1", "--limit-price-usd", "152.9", "--collateral-usdc", "160")
	cmd.Dir = ".."
	cmd.Env = append(os.Environ(), "TRADINGBOT_SHORTS_ENABLED=false")
	return cmd.CombinedOutput()
}
