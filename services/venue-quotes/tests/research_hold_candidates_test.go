package tests

import (
	"errors"
	"strings"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
)

func TestPortfolioHoldUsesModelRanks(t *testing.T) {
	cutoff := time.Date(2026, 12, 16, 18, 7, 0, 0, time.UTC)
	now := cutoff.Add(8 * time.Second)
	_, _, profiles := shadowResearchJob(t, cutoff, 0)
	config := profiles[0]
	config.TradableMints = []string{nvdaMint, shadowAppleMint}
	job, err := jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
		Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64), AsOf: cutoff, Slot: cutoff.Truncate(time.Hour),
		MarkObservedAt: cutoff, USDC: 100_000_000, USDCUSD: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name        string
		actions     []string
		first, next int
		valid       bool
	}{
		{"model order differs from watchlist", []string{"HOLD", "HOLD"}, 2, 1, true},
		{"duplicate model rank", []string{"HOLD", "HOLD"}, 1, 1, false},
		{"missing model rank", []string{"HOLD", "HOLD"}, 1, 3, false},
		{"portfolio buy", []string{"BUY", "HOLD"}, 1, 2, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			watches := map[string]jupiter_autotrade.HoldWatch{
				"NVDA": {Rank: tt.first, ExpiresAfterSeconds: 240, Confirmation: "Market breadth improves"},
				"AAPL": {Rank: tt.next, ExpiresAfterSeconds: 300, Confirmation: "Price holds the issuer's key level"},
			}
			api := portfolioChoiceAPIWithModel(t, job, now, tt.actions, nil, watches)
			source, err := jupiter_autotrade.NewResearchSource(api.URL, strings.Repeat("a", 64))
			if err != nil {
				t.Fatal(err)
			}
			defer source.CloseIdleConnections()
			result, err := source.Result(t.Context(), job, now, time.Minute)
			if !tt.valid {
				if !errors.Is(err, jupiter_autotrade.ErrResearchResultInvalid) {
					t.Fatalf("invalid model ranks should be rejected, got %v", err)
				}
				return
			}
			if err != nil || len(result.Decisions) != 2 || result.Signal == nil || result.Signal.Side != "HOLD" {
				t.Fatalf("invalid HOLD result: %+v, %v", result, err)
			}
			for _, decision := range result.Decisions {
				if decision.HoldWatch == nil || *decision.HoldWatch != watches[decision.Symbol] || decision.FollowUp != nil {
					t.Fatalf("expected the model's watch without a scheduled plan for %s: %+v", decision.Symbol, decision)
				}
			}
		})
	}
}
