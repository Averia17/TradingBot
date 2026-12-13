package tests

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/quotes"
)

func TestResearchShadowControl(t *testing.T) {
	for _, test := range []struct {
		name        string
		positionCap string
		entryStatus string
	}{
		{"buys_without_model_buy", "1", "entered"},
		{"respects_wallet_position_cap", "0.05", "probe_exceeds_buy_allowance"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			dsn := fixtureJournalURL(t)
			if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
				t.Fatal(err)
			}
			journal, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(journal.Close)
			at := time.Date(2026, 12, 7, 17, 7, 0, 0, time.UTC)
			_, root, profiles := shadowResearchJob(t, at, 0)
			profiles[0].MaxPositionPct = test.positionCap
			job, err := jupiter_autotrade.BuildResearchJob(profiles[0], jupiter_autotrade.ResearchSnapshot{
				Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64),
				AsOf: at, Slot: at.Truncate(time.Hour), MarkObservedAt: at,
				USDC: 100_000_000, USDCUSD: "1", MarkUSD: "100",
			})
			if err != nil {
				t.Fatal(err)
			}
			completed := at.Add(time.Second)
			outcome := make(chan jupiter_autotrade.ResearchPoll, 1)
			outcome <- jupiter_autotrade.ResearchPoll{Status: "completed", DecisionID: "baseline", Action: "HOLD",
				RunID: "00000000-0000-4000-8000-000000000001", CompletedAt: completed, ExpiresAt: at.Add(time.Minute),
				Decisions: []jupiter_autotrade.ResearchDecision{
					{Symbol: "NVDA", ID: "baseline", Action: "HOLD", MinHours: 24, MaxHours: 24},
					{Symbol: "AAPL", ID: "model-hold", Action: "HOLD", MinHours: 24, MaxHours: 24},
				}}
			entryMarket := shadowFixtureMarket(func(_ context.Context, request quotes.Request) (quotes.Observation, error) {
				amount := "1000000"
				if request.OutputMint == usdcMint {
					amount = "9900000"
				}
				return shadowExitTestQuote(request, completed, amount), nil
			})
			if err := journal.ObserveShadow(ctx, entryMarket, job, root, profiles, "10000000", outcome, nil); err != nil {
				t.Fatal(err)
			}
			checkpointAt, fixedAt := completed.Add(30*time.Minute), completed.Add(24*time.Hour)
			calls := 0
			exits := func(at time.Time, amount string) shadowFixtureMarket {
				return func(_ context.Context, request quotes.Request) (quotes.Observation, error) {
					calls++
					if request.InputMint != shadowAppleMint || request.OutputMint != usdcMint || request.InAmount != "1000000" {
						t.Errorf("control exit must use the screener's mint and original quoted quantity: %+v", request)
					}
					return shadowExitTestQuote(request, at.Add(time.Second), amount), nil
				}
			}
			collected, err := journal.CollectShadowCheckpoint(ctx, exits(checkpointAt, "9700000"), fixtureOwner, checkpointAt.Add(2*time.Second), nil)
			if err != nil || collected != (test.entryStatus == "entered") {
				t.Fatalf("unexpected checkpoint: %v %v", collected, err)
			}
			collected, err = journal.CollectShadowOutcome(ctx, exits(fixedAt, "10500000"), fixtureOwner, fixedAt.Add(2*time.Second), nil)
			if err != nil || !collected {
				t.Fatalf("collect timed exit: %v %v", collected, err)
			}
			windows, err := journal.RecentShadowWindows(ctx, fixtureOwner, nil)
			if err != nil || len(windows) != 1 {
				t.Fatalf("load window: %d %v", len(windows), err)
			}
			var after struct {
				Comparison struct {
					Screener struct {
						Status string
					}
					Control struct {
						Status string
						ID     string `json:"decision_id"`
						Asset  struct{ Symbol string }
					}
				}
			}
			if err := json.Unmarshal(windows[0].After, &after); err != nil {
				t.Fatal(err)
			}
			entry := after.Comparison
			if entry.Screener.Status != "cash" || entry.Control.Status != test.entryStatus ||
				entry.Control.Asset.Symbol != "AAPL" || entry.Control.ID != "" {
				t.Fatalf("unexpected matched entry: %+v", entry)
			}
			var fixed struct {
				Delta   *string `json:"screener_minus_control_bps"`
				Control struct{ Status string }
			}
			if err := json.Unmarshal(windows[0].Exit, &fixed); err != nil {
				t.Fatal(err)
			}
			experiment := windows[0].ExitExperiment
			if test.entryStatus != "entered" {
				if experiment != nil || fixed.Control.Status != "no_entry" || fixed.Delta != nil || calls != 0 {
					t.Fatalf("ineligible control produced a result: %+v, quotes=%d", fixed, calls)
				}
				return
			}
			if fixed.Control.Status != "observed" || fixed.Delta == nil || *fixed.Delta != "-500.0000" ||
				experiment == nil || experiment.Control == nil || experiment.Control.Status != "stop_loss" ||
				experiment.ScreenerMinusControlBPS != "300.0000" || calls != 2 {
				t.Fatalf("unexpected paired results: fixed=%+v barrier=%+v quotes=%d", fixed, experiment, calls)
			}
		})
	}
}
