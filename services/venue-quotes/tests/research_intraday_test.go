package tests

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/quotes"
)

func TestIntradayHoldQueuesResearchAndPersistsShadowQuotesForWatchlist(t *testing.T) {
	dsn := fixtureJournalURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	completed := time.Now().UTC().Truncate(time.Microsecond)
	config := intradayWatchlistFixture(t, completed.Add(-2*time.Minute))
	quoted := map[string]string{}
	var observationOnly []string
	actions := make([]string, len(config.Scope.Securities))
	sourceName := jupiter_autotrade.IntradayBreakout
	plans := map[string]*jupiter_autotrade.FollowUpPlan{}
	for i, binding := range config.Scope.Securities {
		actions[i] = "HOLD"
		plans[binding.Symbol] = &jupiter_autotrade.FollowUpPlan{
			Source: &sourceName, DelaySeconds: 1 + i, IntervalSeconds: 60, MaxChecks: 3,
		}
		mint := config.TradableMints[i]
		if mint != "" {
			quoted[binding.Symbol] = mint
		} else {
			observationOnly = append(observationOnly, binding.Symbol)
		}
	}
	wallet := jupiter_autotrade.ResearchSnapshot{
		Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64), Slot: completed.Add(-2 * time.Minute).Truncate(time.Hour),
		AsOf: completed.Add(-2 * time.Minute), MarkObservedAt: completed.Add(-2 * time.Minute), USDC: 100_000_000, USDCUSD: "1",
	}
	parent, err := jupiter_autotrade.BuildResearchJob(config, wallet)
	if err != nil {
		t.Fatal(err)
	}
	rankedSymbols := []string{"TSM", "SPCX", "NVDA", "AMZN", "ORCL"}
	watches := make(map[string]jupiter_autotrade.HoldWatch, len(rankedSymbols))
	for i, symbol := range rankedSymbols {
		watches[symbol] = jupiter_autotrade.HoldWatch{
			Rank: i + 1, ExpiresAfterSeconds: 600 - 100*i,
			Confirmation: "Закрытие выше уровня пробоя " + symbol + strings.Repeat(" при сохранении объёма", 8),
		}
	}
	parentAPI := portfolioChoiceAPIWithModel(t, parent, completed, actions, plans, watches)
	source, err := jupiter_autotrade.NewResearchSource(parentAPI.URL, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer source.CloseIdleConnections()
	if err := source.Start(ctx, parent); err != nil {
		t.Fatal(err)
	}
	result, err := source.Result(ctx, parent, completed, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := journal.ScheduleResearchFollowUps(ctx, parent, result, jupiter_autotrade.ResearchNoticeOptions{WatchEarly: true}); err != nil {
			t.Fatal(err)
		}
	}
	requests := make(chan json.RawMessage, 2*len(quoted))
	api := startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var wire json.RawMessage
		var request struct {
			ID        string `json:"job_id"`
			Portfolio struct {
				AsOf time.Time `json:"as_of"`
			} `json:"portfolio"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/research/jobs" ||
			json.NewDecoder(r.Body).Decode(&wire) != nil || json.Unmarshal(wire, &request) != nil {
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		requests <- wire
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"job_id": request.ID, "request": wire,
			"created_at": request.Portfolio.AsOf, "status": "queued"})
	}))
	child, err := jupiter_autotrade.NewResearchSource(api.URL, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	defer child.CloseIdleConnections()
	quoteRequests := make(chan quotes.Request, 4*len(quoted))
	market := shadowFixtureMarket(func(_ context.Context, request quotes.Request) (quotes.Observation, error) {
		quoteRequests <- request
		amount := "82000000"
		if request.InputMint != jupiter_autotrade.USDCMint {
			amount = "99500000"
		}
		return shadowExitTestQuote(request, time.Now().UTC(), amount), nil
	})
	worker, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	notices := make(chan string, 2)
	go func() {
		done <- journal.RunResearchFollowUps(worker,
			func(_ context.Context, task jupiter_autotrade.FollowUpTask) (*jupiter_autotrade.ResearchJob, error) {
				if quoted[task.Symbol] != task.Mint || task.Mint == "" || task.Parent == nil ||
					task.Parent.Action != "HOLD" || task.Plan.TriggerSource() != jupiter_autotrade.IntradayBreakout {
					return nil, jupiter_autotrade.ErrResearchResultInvalid
				}
				childConfig := config
				childConfig.SecurityID = task.SecurityID
				childConfig.InstrumentID = "solana:" + task.Mint
				childConfig.Scope = &jupiter_autotrade.ResearchScope{WatchlistRevision: 1,
					Securities: []jupiter_autotrade.ResearchSecurityBinding{{Symbol: task.Symbol, SecurityID: task.SecurityID}}}
				childConfig.TradableMints = []string{task.Mint}
				at := time.Now().UTC().Truncate(time.Microsecond)
				snapshot := wallet
				snapshot.AsOf, snapshot.MarkObservedAt = at, at
				job, err := jupiter_autotrade.BuildResearchJob(childConfig, snapshot)
				if err != nil {
					return nil, err
				}
				price := "100.25"
				if task.Symbol == "NVDA" {
					price = "120.67099762"
				}
				job, err = job.ForFollowUp(jupiter_autotrade.FollowUpObservation{
					ParentJobID: task.ParentJobID, ExpiresAt: task.ExpiresAt, ObservedAt: at,
					ObservedPriceUSD: "120.90", Trigger: task.Plan, ParentDecision: task.Parent,
					ArchiveEvent: &jupiter_autotrade.FollowUpArchiveEvent{Provider: "yahoo-finance", RecordID: "intraday-breakout",
						Revision: 1, OccurredAt: at.Truncate(time.Minute), IngestedAt: at, PriceUSD: price},
				})
				return &job, err
			}, child.Start, func(_ context.Context, _ string, brief string) error {
				notices <- brief
				return nil
			},
			jupiter_autotrade.FollowUpResultObserver{Market: market, EarlyShadowUSDC: "100000000",
				Read: func(context.Context, jupiter_autotrade.ResearchJob) (jupiter_autotrade.ResearchPoll, error) {
					return jupiter_autotrade.ResearchPoll{Status: "queued"}, nil
				}},
		)
	}()
	defer func() {
		stop()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	seen := map[string]bool{}
	for range len(quoted) {
		select {
		case raw := <-requests:
			var job struct {
				ID          string                                `json:"job_id"`
				Symbols     []string                              `json:"requested_symbols"`
				Observation jupiter_autotrade.FollowUpObservation `json:"follow_up_observation"`
			}
			if err := json.Unmarshal(raw, &job); err != nil || len(job.Symbols) != 1 ||
				job.Observation.ParentJobID != parent.ID || job.Observation.ArchiveEvent == nil {
				t.Fatalf("missing breakout in follow-up: %s (%v)", raw, err)
			}
			symbol := job.Symbols[0]
			if quoted[symbol] == "" || seen[symbol] || (symbol == "NVDA" && job.Observation.ArchiveEvent.PriceUSD != "120.67099762") {
				t.Fatalf("unexpected breakout follow-up for %s", symbol)
			}
			seen[symbol] = true
			sample, err := journal.FollowUpShadowQuotes(ctx, fixtureOwner, job.ID)
			if err != nil || !strings.Contains(string(sample), quoted[symbol]) ||
				!strings.Contains(string(sample), `"out_amount": "99500000"`) || !strings.Contains(string(sample), `"out_amount": "82000000"`) {
				t.Fatalf("missing durable two-sided shadow quotes for %s: %s (%v)", symbol, sample, err)
			}
		case <-ctx.Done():
			t.Fatalf("only received breakouts for %v", seen)
		}
	}
	if len(quoteRequests) != 2*len(quoted) {
		t.Fatalf("expected a quote per side for each authorized route, got %d", len(quoteRequests))
	}
	for range len(quoted) {
		buy, sell := <-quoteRequests, <-quoteRequests
		if buy.InputMint != jupiter_autotrade.USDCMint || buy.InAmount != "100000000" ||
			sell.InputMint != buy.OutputMint || sell.OutputMint != jupiter_autotrade.USDCMint || sell.InAmount != "82000000" {
			t.Fatalf("incorrect shadow quote pair: %+v %+v", buy, sell)
		}
	}
	select {
	case brief := <-notices:
		previous := -1
		for i, symbol := range rankedSymbols {
			rank := strings.Index(brief, fmt.Sprintf("\n%d. %s ·", i+1, symbol))
			if rank <= previous || !strings.Contains(brief, "Закрытие выше уровня пробоя "+symbol) {
				t.Fatalf("notice did not use the model's ranking and confirmation: %q", brief)
			}
			previous = rank
		}
		if len(brief) > 3500 || !utf8.ValidString(brief) || !strings.Contains(brief, "HOLD (20) — AAPL, AMZN, ANT") {
			t.Fatalf("unexpected long watchlist notice: %q", brief)
		}
		_, watched, found := strings.Cut(brief, "\nМинутное наблюдение HOLD — ")
		if !found || len(strings.Split(watched, ", ")) != len(quoted) {
			t.Fatalf("incorrect minute watch coverage: %q", brief)
		}
		for _, symbol := range observationOnly {
			if slices.Contains(strings.Split(watched, ", "), symbol) {
				t.Fatalf("watch was scheduled without an authorized route for %s", symbol)
			}
		}
	case <-ctx.Done():
		t.Fatal("missing durable HOLD notice")
	}
	select {
	case <-requests:
		t.Fatal("duplicate follow-up")
	case <-time.After(1500 * time.Millisecond):
	}
}

func intradayWatchlistFixture(t *testing.T, at time.Time) jupiter_autotrade.ResearchConfig {
	t.Helper()
	type fields = map[string]any
	root := t.TempDir()
	write := func(name string, document fields) jupiter_autotrade.ResearchReference {
		t.Helper()
		raw, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return jupiter_autotrade.ResearchReference{Ref: name, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
	}
	raw, err := os.ReadFile("testdata/intraday_shadow_watchlist.json")
	if err != nil {
		t.Fatal(err)
	}
	var assets []struct{ Symbol, Mint string }
	if err := json.Unmarshal(raw, &assets); err != nil {
		t.Fatal(err)
	}
	scope := &jupiter_autotrade.ResearchScope{WatchlistRevision: 1}
	config := jupiter_autotrade.ResearchConfig{
		ArchiveRoot: root, InstrumentID: "solana:" + nvdaMint, SecurityID: "fixture-nvda", Scope: scope,
		PolicyVersion: "test-v1", MaxPositionPct: "1", MaxArchiveAge: time.Hour, MaxMarkAge: time.Minute,
	}
	var entries, records []fields
	for _, asset := range assets {
		identity := "fixture-" + strings.ToLower(asset.Symbol)
		scope.Securities = append(scope.Securities, jupiter_autotrade.ResearchSecurityBinding{Symbol: asset.Symbol, SecurityID: identity})
		config.TradableMints = append(config.TradableMints, asset.Mint)
		entry := fields{"symbol": asset.Symbol, "security_id": identity, "record_providers": []string{"yahoo-finance"},
			"available_at": at.AddDate(-1, 0, 0), "effective_at": at.AddDate(-1, 0, 0)}
		if asset.Mint != "" {
			entry["instrument"] = fields{"instrument_id": "solana:" + asset.Mint, "registry_version": "test-v1", "decimals": 8}
		}
		entries = append(entries, entry)
		records = append(records, fields{"kind": "bar", "provider": "yahoo-finance", "record_id": "market-price",
			"symbol": asset.Symbol, "revision": 1, "event_time": at, "available_at": at, "ingested_at": at,
			"payload": fields{"security_id": identity, "price_usd": "100"}})
	}
	config.IdentityRegistry = write("registry.json", fields{"schema_version": "0.1", "universe_provider": "roster", "entries": entries})
	config.DataManifest = write("market.json", fields{"schema_version": "0.2", "source_mode": "local_archive", "records": records})
	return config
}
