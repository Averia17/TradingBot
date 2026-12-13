package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/quotes"
)

func TestResearchShadowExitExperiment(t *testing.T) {
	tests := []struct {
		name        string
		first       string
		second      string
		status      string
		barrierBPS  string
		checkpoints int
	}{
		{"stop_before_rally", "9800000", "10600000", "stop_loss", "-200.0000", 2},
		{"target_before_decline", "10300000", "9700000", "take_profit", "300.0000", 2},
		{"gap_before_rally", "rate_limited", "10600000", "coverage_gap", "", 2},
		{"missed_window_before_rally", "window_missed", "10600000", "coverage_gap", "", 2},
		{"otherwise_exit_at_horizon", "10100000", "10100000", "time_limit", "500.0000", 47},
	}
	for _, test := range tests {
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
			job, root, profiles := shadowResearchJob(t, at, 0)
			completed := at.Add(time.Second)
			outcome := make(chan jupiter_autotrade.ResearchPoll, 1)
			outcome <- jupiter_autotrade.ResearchPoll{Status: "completed", DecisionID: "baseline", Action: "HOLD",
				RunID: "00000000-0000-4000-8000-000000000001", CompletedAt: completed, ExpiresAt: at.Add(time.Minute),
				Decisions: []jupiter_autotrade.ResearchDecision{
					{Symbol: "NVDA", ID: "baseline", Action: "HOLD", MinHours: 24, MaxHours: 24},
					{Symbol: "AAPL", ID: "alternative", Action: "BUY", BuyUSDC: 10_000_000, ExpectedReturnPct: "3", MinHours: 24, MaxHours: 24},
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
			firstDue := completed.Add(30 * time.Minute)
			if collected, err := journal.CollectShadowCheckpoint(ctx, entryMarket, fixtureOwner, firstDue.Add(-time.Second), nil); err != nil || collected {
				t.Fatalf("checkpoint collected before it was due: %v %v", collected, err)
			}
			var sells atomic.Int32
			market := func(at time.Time, amount string) shadowFixtureMarket {
				return func(_ context.Context, request quotes.Request) (quotes.Observation, error) {
					sells.Add(1)
					if request.InputMint != shadowAppleMint || request.OutputMint != usdcMint || request.InAmount != "1000000" {
						t.Errorf("checkpoint must quote a sale of the original token quantity: %+v", request)
					}
					if amount == "rate_limited" {
						return quotes.Observation{}, quotes.ErrRateLimited
					}
					return shadowExitTestQuote(request, at.Add(time.Second), amount), nil
				}
			}
			plannedSells := 0
			for i := range test.checkpoints {
				due := firstDue.Add(time.Duration(i) * 30 * time.Minute)
				amount := test.second
				if i == 0 {
					amount = test.first
				}
				probeAt := due.Add(2 * time.Second)
				if amount == "window_missed" {
					probeAt = due.Add(5 * time.Minute)
				}
				attempt := func() bool {
					collected, err := journal.CollectShadowCheckpoint(ctx, market(due, amount), fixtureOwner, probeAt, nil)
					if err != nil {
						t.Errorf("collect checkpoint %d: %v", i+1, err)
					}
					return collected
				}
				if i == 0 {
					done := make(chan bool, 2)
					for range 2 {
						go func() { done <- attempt() }()
					}
					if first, second := <-done, <-done; first == second {
						t.Fatalf("one worker must collect the checkpoint: %v %v", first, second)
					}
				} else if !attempt() {
					t.Fatalf("checkpoint %d not recorded", i+1)
				}
				if amount != "window_missed" && jupiter_autotrade.XStocksResearchOpen(due) {
					plannedSells++
				}
			}
			if int(sells.Load()) != plannedSells {
				t.Fatalf("identical arms must share a quote: got %d, want %d", sells.Load(), plannedSells)
			}
			fixedDue := completed.Add(24 * time.Hour)
			collected, err := journal.CollectShadowOutcome(ctx, market(fixedDue, "10500000"), fixtureOwner, fixedDue.Add(2*time.Second), nil)
			if err != nil || !collected {
				t.Fatalf("timed exit not recorded: %v %v", collected, err)
			}
			windows, err := journal.RecentShadowWindows(ctx, fixtureOwner, nil)
			if err != nil || len(windows) != 1 || windows[0].ExitExperiment == nil {
				t.Fatalf("load experiment: %+v %v", windows, err)
			}
			experiment := windows[0].ExitExperiment
			if experiment.Baseline.Status != "cash" || !reflect.DeepEqual(experiment.Batch, experiment.Screener) {
				t.Fatalf("unexpected experiment arms: %+v %+v %+v", experiment.Baseline, experiment.Batch, experiment.Screener)
			}
			if experiment.Control == nil || !reflect.DeepEqual(*experiment.Control, experiment.Screener) {
				t.Fatalf("identical entries must lead to identical exits: %+v vs %+v", experiment.Control, experiment.Screener)
			}
			wantDelta := "0.0000"
			if test.status == "coverage_gap" {
				wantDelta = ""
			}
			if experiment.ScreenerMinusControlBPS != wantDelta {
				t.Fatalf("paired delta for %s: %q, want %q", test.status, experiment.ScreenerMinusControlBPS, wantDelta)
			}
			if experiment.Batch.Status != test.status || experiment.Batch.ReturnBPS != test.barrierBPS ||
				len(experiment.Checkpoints) != 47 || experiment.Batch.Pending != 47-test.checkpoints {
				t.Fatalf("unexpected barrier result: %+v", experiment.Batch)
			}
			if test.name == "stop_before_rally" && (experiment.Batch.BestBPS != "600.0000" || experiment.Batch.WorstBPS != "-200.0000") {
				t.Fatalf("early stop must retain later observations for comparison: %+v", experiment.Batch)
			}
			var fixed struct {
				Batch struct {
					Return string `json:"quoted_return_bps"`
				}
			}
			if err := json.Unmarshal(windows[0].Exit, &fixed); err != nil || fixed.Batch.Return != "500.0000" {
				t.Fatalf("fixed horizon should use its original quote: %s %v", windows[0].Exit, err)
			}
		})
	}
}

func shadowExitTestQuote(request quotes.Request, at time.Time, amount string) quotes.Observation {
	return quotes.Observation{Request: request, Provider: "jupiter", Firmness: "indicative", Route: "metis",
		ProviderRequestID: fmt.Sprintf("shadow-%d", at.Unix()), RequestedAt: at,
		ObservedAt: at, OutAmount: amount, MinOutAmount: amount}
}
