package tests

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/quotes"
)

func TestResearchShadowVariantsAndCatalyst(t *testing.T) {
	dsn := fixtureJournalURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	at := time.Date(2026, 12, 7, 17, 7, 0, 0, time.UTC)
	job, root, profiles := shadowResearchJob(t, at, 0)
	completed := at.Add(time.Second)
	outcome := make(chan jupiter_autotrade.ResearchPoll, 1)
	outcome <- jupiter_autotrade.ResearchPoll{Status: "completed", DecisionID: "baseline", Action: "BUY",
		RunID: "00000000-0000-4000-8000-000000000001", CompletedAt: completed,
		ExpiresAt: completed.Add(12 * time.Minute), BatchExpiresAt: completed.Add(30 * time.Minute),
		Usage: &jupiter_autotrade.ShadowModelUsage{InputTokens: 140, OutputTokens: 26},
		Decisions: []jupiter_autotrade.ResearchDecision{
			{Symbol: "NVDA", ID: "baseline", Action: "BUY", BuyUSDC: 30_000_000, ExpectedReturnPct: "10", MinHours: 72, MaxHours: 72},
			{Symbol: "AAPL", ID: "one-day", Action: "BUY", BuyUSDC: 30_000_000, ExpectedReturnPct: "3", Confidence: "0.8", MinHours: 24, MaxHours: 24},
		}}
	market := func(at time.Time, sellRatio uint64) shadowFixtureMarket {
		return func(_ context.Context, request quotes.Request) (quotes.Observation, error) {
			in, err := strconv.ParseUint(request.InAmount, 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			amount := in / 10
			if request.OutputMint == usdcMint {
				amount = in * sellRatio / 10
			}
			return shadowExitTestQuote(request, at, strconv.FormatUint(amount, 10)), nil
		}
	}
	if err := journal.ObserveShadow(ctx, market(completed, 99), job, root, profiles, "10000000", outcome, nil); err != nil {
		t.Fatal(err)
	}
	collectVariant := func(due time.Time, sellRatio uint64) {
		t.Helper()
		if collected, err := journal.CollectShadowVariant(ctx, market(due.Add(time.Second), sellRatio), fixtureOwner, due); err != nil || !collected {
			t.Fatalf("collect variant at %s: %v %v", due, collected, err)
		}
	}
	collectVariant(completed, 99)
	collectVariant(completed, 99)
	collectVariant(completed.Add(5*time.Minute), 99)
	collectVariant(completed.Add(15*time.Minute), 99)
	checkpoint := completed.Add(30 * time.Minute)
	event := func(id string, eventAt, availableAt time.Time) map[string]any {
		return map[string]any{"kind": "filing", "provider": "sec-edgar", "record_id": id, "symbol": "AAPL",
			"revision": 1, "event_time": eventAt, "available_at": availableAt, "ingested_at": availableAt,
			"payload": map[string]string{"security_id": "fixture-aapl", "form": "8-K", "cik": "0000320193"}}
	}
	raw, err := json.Marshal(map[string]any{"schema_version": "0.2", "source_mode": "local_archive",
		"records": []map[string]any{
			event("filing-future-ingestion", completed.Add(2*time.Minute), checkpoint.Add(time.Second)),
			event("verified-earnings", completed.Add(4*time.Minute), completed.Add(5*time.Minute)),
		}})
	if err != nil {
		t.Fatal(err)
	}
	ref := jupiter_autotrade.ResearchReference{Ref: "events.json", SHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
	if err := os.WriteFile(filepath.Join(root, ref.Ref), raw, 0600); err != nil {
		t.Fatal(err)
	}
	collected, err := journal.CollectShadowCheckpoint(ctx, market(checkpoint.Add(time.Second), 103), fixtureOwner, checkpoint,
		func() (string, jupiter_autotrade.ResearchReference, error) { return root, ref, nil })
	if err != nil || !collected {
		t.Fatalf("collect event checkpoint: %v %v", collected, err)
	}
	exitDue := completed.Add(24 * time.Hour)
	for range 4 {
		collectVariant(exitDue, 105)
	}
	if collected, err := journal.CollectShadowOutcome(ctx, market(exitDue.Add(time.Second), 104), fixtureOwner, exitDue, nil); err != nil || !collected {
		t.Fatalf("collect main outcome: %v %v", collected, err)
	}
	windows, err := journal.RecentShadowWindows(ctx, fixtureOwner, nil)
	if err != nil || len(windows) != 1 {
		t.Fatalf("load window: %d %v", len(windows), err)
	}
	var variants []struct {
		Plan struct {
			Name string
			ID   string `json:"decision_id"`
		}
		Entry struct {
			Status string
			Valid  bool `json:"live_signal_valid_at_quote"`
		}
		Exit struct {
			Status string
			PnL    string `json:"quoted_pnl_usdc_raw"`
		}
	}
	if err := json.Unmarshal(windows[0].EntryExperiments, &variants); err != nil || len(variants) != 4 {
		t.Fatalf("invalid variant export: %s %v", windows[0].EntryExperiments, err)
	}
	for _, trial := range variants {
		if trial.Plan.ID != "one-day" || trial.Entry.Status != "entered" || trial.Exit.Status != "observed" ||
			trial.Entry.Valid != (trial.Plan.Name != "delay_15m") {
			t.Fatalf("invalid variant: %+v", trial)
		}
	}
	summary, err := jupiter_autotrade.SummarizeShadowWindows(windows)
	if err != nil || summary.Comparisons["delay_15m_research_only"].MeanBPS != "100.0000" ||
		summary.Comparisons["delay_5m_price_limit"].MeanBPS != "100.0000" ||
		summary.Comparisons["delay_15m_price_limit"].MeanBPS != "-400.0000" ||
		summary.Comparisons["half_size"].MeanUSDC != "-0.150000" || summary.Comparisons["double_size"].MeanUSDC != "0.600000" ||
		summary.Comparisons["batch_filing_review_vs_24h"].MeanBPS != "-100.0000" ||
		summary.Confidence["0.80_to_1.00"].Positive != 1 || summary.UsageReceipts != 1 || summary.ModelUsage.InputTokens != 140 {
		t.Fatalf("unexpected summary: %+v %v", summary, err)
	}
	batch := windows[0].ExitExperiment.Batch
	if batch.EventReview == nil || batch.EventReview.Event.ID != "verified-earnings" || batch.EventReview.Manifest != ref {
		t.Fatalf("review must use the visible filing and archive pin: %+v", batch)
	}
}
