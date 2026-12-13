package tests

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
	"tradingbot/venue-quotes/internal/yahoo_finance"
)

const shadowAppleMint = "XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp"

func shadowResearchJob(t *testing.T, at time.Time, held uint64) (jupiter_autotrade.ResearchJob, string, []jupiter_autotrade.ResearchConfig) {
	t.Helper()
	root := t.TempDir()
	write := func(name string, document any) jupiter_autotrade.ResearchReference {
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
	assets := []jupiter_autotrade.ShadowAsset{
		{Symbol: "NVDA", SecurityID: "fixture-nvda", Mint: nvdaMint},
		{Symbol: "AAPL", SecurityID: "fixture-aapl", Mint: shadowAppleMint},
	}
	type fields = map[string]any
	var entries, records []fields
	listed := at.AddDate(0, -6, 0)
	row := func(asset jupiter_autotrade.ShadowAsset, kind, provider, id string, revision int, event, ingest time.Time, payload fields) fields {
		payload["security_id"] = asset.SecurityID
		return fields{"symbol": asset.Symbol, "kind": kind, "provider": provider, "record_id": id,
			"revision": revision, "event_time": event, "available_at": ingest, "ingested_at": ingest, "payload": payload}
	}
	for i, asset := range assets {
		entries = append(entries, fields{"symbol": asset.Symbol, "security_id": asset.SecurityID,
			"effective_at": listed, "available_at": listed, "record_providers": []string{"yahoo-finance", "issuer"},
			"sec_cik":    "0000320193",
			"instrument": fields{"instrument_id": "solana:" + asset.Mint, "registry_version": "test-v1", "decimals": 8}})
		catalyst := at.Add(-time.Duration(90-50*i) * time.Minute)
		closeAt := at.Add(-20 * time.Hour)
		tradeAt := at.Add(-5 * time.Minute)
		records = append(records,
			row(asset, "listing", "roster", "listed", 1, listed, listed, fields{"status": "listed", "effective_at": listed}),
			row(asset, "news", "issuer", "release", 1, catalyst, catalyst, fields{"headline": "fixture release"}),
			row(asset, "bar", "yahoo-finance", "completed-daily-technical", 1, closeAt, closeAt,
				fields{"currency": "USD", "event_time_basis": "daily_bar_label", "close": "100.00"}),
			row(asset, "bar", "yahoo-finance", "market-price", 1, tradeAt, tradeAt,
				fields{"currency": "USD", "quote_type": "regular_market_last_trade", "price_usd": "103.00"}),
			// These later arrivals must not change the selection from the frozen snapshot.
			row(asset, "bar", "yahoo-finance", "market-price", 2, tradeAt, at.Add(time.Second),
				fields{"currency": "USD", "quote_type": "regular_market_last_trade", "price_usd": "98.00"}),
		)
	}
	registry := write("registry.json", fields{"schema_version": "0.1", "universe_provider": "roster", "entries": entries})
	archive := write("market.json", fields{"schema_version": "0.2", "source_mode": "local_archive", "records": records})
	scope := &jupiter_autotrade.ResearchScope{WatchlistRevision: 1}
	for _, asset := range assets {
		scope.Securities = append(scope.Securities, jupiter_autotrade.ResearchSecurityBinding{Symbol: asset.Symbol, SecurityID: asset.SecurityID})
	}
	profiles := make([]jupiter_autotrade.ResearchConfig, 0, len(assets))
	for _, asset := range assets {
		profiles = append(profiles, jupiter_autotrade.ResearchConfig{ArchiveRoot: root, DataManifest: archive,
			IdentityRegistry: registry, InstrumentID: "solana:" + asset.Mint, SecurityID: asset.SecurityID,
			PolicyVersion: "test-v1", MaxPositionPct: "1", MaxArchiveAge: time.Hour, MaxMarkAge: time.Minute, Scope: scope})
	}
	job, err := jupiter_autotrade.BuildResearchJob(profiles[0], jupiter_autotrade.ResearchSnapshot{
		Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("a", 64), AsOf: at, Slot: at.Truncate(time.Hour),
		MarkObservedAt: at, USDC: 100_000_000, NVDAx: held, USDCUSD: "1", MarkUSD: "100",
	})
	if err != nil {
		t.Fatal(err)
	}
	return job, root, profiles
}

type shadowFixtureMarket func(context.Context, quotes.Request) (quotes.Observation, error)

func (market shadowFixtureMarket) Quote(ctx context.Context, request quotes.Request) (quotes.Observation, error) {
	return market(ctx, request)
}

func TestResearchShadowProspectiveOutcome(t *testing.T) {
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
	completed := at.Add(15 * time.Second)
	due := completed.Add(24 * time.Hour)
	var calls atomic.Int32
	var markingExit atomic.Bool
	var stockCalls atomic.Int32
	refTime := func() time.Time {
		if markingExit.Load() {
			return due.Add(2 * time.Second)
		}
		return completed.Add(time.Second)
	}
	yahooServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v8/finance/chart/AAPL" ||
			r.URL.Query().Get("includePrePost") != "false" {
			t.Errorf("unexpected stock trade request: %s %s", r.Method, r.URL)
			http.Error(w, "unexpected reference request", http.StatusBadRequest)
			return
		}
		stockCalls.Add(1)
		price := "490.0"
		if markingExit.Load() {
			price = "520.0"
		}
		fmt.Fprintf(w, `{"chart":{"result":[{"meta":{"symbol":"AAPL","currency":"USD","instrumentType":"EQUITY","regularMarketPrice":%s,"regularMarketTime":%d}}],"error":null}}`,
			price, refTime().Unix())
	}))
	t.Cleanup(yahooServer.Close)
	yahoo := yahoo_finance.NewWithTransport(newFixtureTransport(t, "query1.finance.yahoo.com", yahooServer))
	t.Cleanup(yahoo.CloseIdleConnections)
	reference := &jupiter_autotrade.ShadowReferenceSource{
		Stock: func(ctx context.Context, symbol string) (yahoo_finance.StockTrade, error) {
			stock, err := yahoo.RegularTrade(ctx, symbol)
			stock.ObservedAt = refTime()
			return stock, err
		},
		Mint: func(_ context.Context, mint string) (solana_balance.XStockMintObservation, error) {
			return solana_balance.XStockMintObservation{Symbol: "AAPLx", Mint: mint, Decimals: 8,
				TokenProgram: "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb", ContextSlot: 101,
				ChainUnixTimestamp: refTime().Unix(), ObservedAt: refTime(), MintDataSHA256: strings.Repeat("c", 64),
				Scale: solana_balance.XStockMintScale{Multiplier: "2", NewMultiplier: "2", EffectiveMultiplier: "2"}}, nil
		},
		FX: func(_ context.Context, mint string) (jupiter.Price, error) {
			return jupiter.Price{SchemaVersion: "1", Network: quotes.SolanaMainnet, Mint: mint, Decimals: 6,
				USDPrice: "1.0", BlockID: 100, RequestedAt: refTime(), ObservedAt: refTime()}, nil
		},
	}
	market := shadowFixtureMarket(func(_ context.Context, request quotes.Request) (quotes.Observation, error) {
		n := calls.Add(1)
		requested, amount := at.Add(time.Duration(n)*time.Millisecond), "1000000"
		if request.OutputMint == usdcMint {
			amount = "9900000"
		}
		if n > 4 {
			requested = completed.Add(time.Duration(n) * time.Millisecond)
		}
		if n == 9 {
			if request.InputMint != shadowAppleMint || request.OutputMint != usdcMint || request.InAmount != "1000000" {
				t.Errorf("exit must sell exactly the alternative's quoted token quantity: %+v", request)
			}
			requested, amount = due.Add(time.Second), "10500000"
		}
		if n == 10 {
			if request.InputMint != usdcMint || request.OutputMint != shadowAppleMint || request.InAmount != "10500000" {
				t.Errorf("unexpected exit ask: %+v", request)
			}
			requested, amount = due.Add(2*time.Second), "1000000"
		}
		return quotes.Observation{Request: request, Provider: "jupiter", Firmness: "indicative", Route: "metis",
			ProviderRequestID: fmt.Sprintf("shadow-%d", n), RequestedAt: requested,
			ObservedAt: requested.Add(time.Millisecond), OutAmount: amount, MinOutAmount: amount}, nil
	})
	results := make(chan jupiter_autotrade.ResearchPoll, 1)
	results <- jupiter_autotrade.ResearchPoll{Status: "completed", Action: "HOLD", DecisionID: "baseline", CompletedAt: completed,
		RunID: "00000000-0000-4000-8000-000000000001", ExpiresAt: completed.Add(time.Minute),
		Decisions: []jupiter_autotrade.ResearchDecision{
			{Symbol: "NVDA", ID: "baseline", Action: "HOLD", MinHours: 24, MaxHours: 24},
			{Symbol: "AAPL", ID: "alternative", Action: "BUY", BuyUSDC: 10_000_000, ExpectedReturnPct: "3", MinHours: 24, MaxHours: 24},
		}}
	if err := journal.ObserveShadow(ctx, market, job, root, profiles, "10000000", results, reference); err != nil {
		t.Fatal(err)
	}
	if collected, err := journal.CollectShadowOutcome(ctx, market, fixtureOwner, due.Add(-time.Second), nil); err != nil || collected || calls.Load() != 8 {
		t.Fatalf("exit was collected early: %v %v %d", collected, err, calls.Load())
	}
	journal.Close()
	journal, err = jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer journal.Close()
	markingExit.Store(true)
	outcomes := make(chan bool, 2)
	for range 2 {
		go func() {
			collected, err := journal.CollectShadowOutcome(ctx, market, fixtureOwner, due.Add(3*time.Second), reference)
			if err != nil {
				t.Error(err)
			}
			outcomes <- collected
		}()
	}
	if first, second := <-outcomes, <-outcomes; first == second || calls.Load() != 10 || stockCalls.Load() != 2 {
		t.Fatalf("one claim and a shared exit quote were required: %v %v %d", first, second, calls.Load())
	}
	windows, err := journal.RecentShadowWindows(ctx, fixtureOwner, nil)
	if err != nil || len(windows) != 1 {
		t.Fatalf("load window: %d %v", len(windows), err)
	}
	var after struct {
		Comparison struct {
			Baseline struct{ Status string }
			Screener struct{ Status string }
			Batch    struct {
				Status string
				Edge   string `json:"forecast_less_quote_friction_bps"`
			}
		}
	}
	if err := json.Unmarshal(windows[0].After, &after); err != nil {
		t.Fatal(err)
	}
	if actual := after.Comparison; actual.Baseline.Status != "cash" || actual.Screener.Status != "entered" ||
		actual.Batch.Status != "entered" || actual.Batch.Edge != "200.0000" {
		t.Fatalf("unexpected three-way comparison: %+v", actual)
	}
	type result struct {
		Status      string
		PnL         string `json:"quoted_pnl_usdc_raw"`
		Return      string `json:"quoted_return_bps"`
		Attribution struct {
			Status string
			Stock  string `json:"stock_movement_usd"`
			Basis  string `json:"token_basis_change_usd"`
			Drag   string `json:"quoted_execution_drag_usd"`
			PnL    string `json:"quoted_trade_pnl_usd"`
		}
	}
	var exit struct{ Baseline, Screener, Batch result }
	if err := json.Unmarshal(windows[0].Exit, &exit); err != nil {
		t.Fatal(err)
	}
	if exit.Baseline.Status != "cash" || exit.Baseline.Return != "0.0000" ||
		exit.Batch.Status != "observed" || exit.Batch.PnL != "500000" || exit.Batch.Return != "500.0000" || exit.Screener != exit.Batch {
		t.Fatalf("unexpected quoted results: %+v", exit)
	}
	if a := exit.Batch.Attribution; a.Status != "available" || a.Stock != "0.60000000" ||
		a.Basis != "-0.05000000" || a.Drag != "0.05000000" || a.PnL != "0.50000000" {
		t.Fatalf("unexpected result attribution: %+v", a)
	}
}

func TestResearchShadowMissingExitHasNoReturn(t *testing.T) {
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
	provider := shadowFixtureMarket(func(_ context.Context, request quotes.Request) (quotes.Observation, error) {
		amount := "1000000"
		if request.OutputMint == usdcMint {
			amount = "9900000"
		}
		return quotes.Observation{Request: request, Provider: "jupiter", Firmness: "indicative", Route: "metis",
			ProviderRequestID: "entry", RequestedAt: completed, ObservedAt: completed, OutAmount: amount, MinOutAmount: amount}, nil
	})
	results := make(chan jupiter_autotrade.ResearchPoll, 1)
	results <- jupiter_autotrade.ResearchPoll{Status: "completed", Action: "BUY", DecisionID: "baseline", CompletedAt: completed,
		RunID: "00000000-0000-4000-8000-000000000001", ExpiresAt: completed.Add(time.Minute),
		Decisions: []jupiter_autotrade.ResearchDecision{
			{Symbol: "NVDA", ID: "baseline", Action: "BUY", BuyUSDC: 10_000_000, ExpectedReturnPct: "3", MinHours: 24, MaxHours: 24},
			{Symbol: "AAPL", ID: "alternative", Action: "HOLD", MinHours: 24, MaxHours: 24},
		}}
	stale := &jupiter_autotrade.ShadowReferenceSource{
		Stock: func(_ context.Context, symbol string) (yahoo_finance.StockTrade, error) {
			return yahoo_finance.StockTrade{Provider: "yahoo-finance", Symbol: symbol, PriceUSD: "100",
				TradeAt: completed.Add(-2 * time.Minute), ObservedAt: completed}, nil
		},
		Mint: func(context.Context, string) (solana_balance.XStockMintObservation, error) {
			return solana_balance.XStockMintObservation{}, nil
		},
		FX: func(context.Context, string) (jupiter.Price, error) { return jupiter.Price{}, nil },
	}
	if err := journal.ObserveShadow(ctx, provider, job, root, profiles, "10000000", results, stale); err != nil {
		t.Fatal(err)
	}
	market := shadowFixtureMarket(func(context.Context, quotes.Request) (quotes.Observation, error) {
		t.Fatal("collector requested a quote after the five-minute exit window")
		return quotes.Observation{}, nil
	})
	if collected, err := journal.CollectShadowOutcome(ctx, market, fixtureOwner, completed.Add(24*time.Hour+5*time.Minute), nil); err != nil || !collected {
		t.Fatalf("missed outcome was not recorded: %v %v", collected, err)
	}
	windows, err := journal.RecentShadowWindows(ctx, fixtureOwner, nil)
	if err != nil || len(windows) != 1 {
		t.Fatalf("load window: %d %v", len(windows), err)
	}
	var after struct {
		Comparison struct {
			Baseline struct {
				Status    string
				Reference struct {
					Status  string
					Premium *string `json:"side_premium_bps"`
				}
			}
		}
	}
	if err := json.Unmarshal(windows[0].After, &after); err != nil || after.Comparison.Baseline.Status != "entered" ||
		after.Comparison.Baseline.Reference.Status != "stock_stale" || after.Comparison.Baseline.Reference.Premium != nil {
		t.Fatalf("stale reference must leave the token observation usable: %+v %v", after, err)
	}
	var exit struct {
		Baseline struct {
			Status string
			Return *string `json:"quoted_return_bps"`
		}
	}
	if err := json.Unmarshal(windows[0].Exit, &exit); err != nil || exit.Baseline.Status != "exit_window_missed" || exit.Baseline.Return != nil {
		t.Fatalf("missing price produced a return: %+v %v", exit, err)
	}
}

func TestResearchShadowObservations(t *testing.T) {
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
	defer journal.Close()
	if amount, err := jupiter_autotrade.ShadowProbeAmount(""); err != nil || amount != "" {
		t.Fatalf("shadow observations must require an explicit probe: %q, %v", amount, err)
	}
	budget, err := jupiter_autotrade.ShadowProbeAmount("10000000")
	if err != nil || budget != "10000000" {
		t.Fatalf("configured probe changed: %q, %v", budget, err)
	}
	at := time.Now().UTC()
	job, root, profiles := shadowResearchJob(t, at, 0)
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		input, output, amount := query.Get("inputMint"), query.Get("outputMint"), query.Get("amount")
		if r.Method != http.MethodGet || r.URL.Path != "/swap/v2/order" || len(query) != 3 || query.Has("taker") {
			t.Error("observable quote escaped the read-only market path")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		id := calls.Add(1)
		if id > 8 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		out := "1000000"
		if input == usdcMint {
			if amount != "10000000" || (output != nvdaMint && output != shadowAppleMint) {
				t.Errorf("unexpected buy %s %s", output, amount)
			}
		} else {
			if amount != "1000000" || output != usdcMint || (input != nvdaMint && input != shadowAppleMint) {
				t.Errorf("unexpected sell %s %s", input, amount)
			}
			out = "9900000"
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"inputMint": input, "outputMint": output,
			"inAmount": amount, "outAmount": out, "otherAmountThreshold": out, "swapMode": "ExactIn",
			"router": "metis", "requestId": fmt.Sprintf("test-%d", id), "transaction": nil})
	}))
	t.Cleanup(provider.Close)
	market := jupiter.NewWithTransport("fixture-key", newFixtureTransport(t, "api.jup.ag", provider))
	t.Cleanup(market.CloseIdleConnections)
	result := make(chan jupiter_autotrade.ResearchPoll, 1)
	done := make(chan error, 1)
	go func() { done <- journal.ObserveShadow(ctx, market, job, root, profiles, budget, result, nil) }()

	type sample struct {
		SampledAt time.Time `json:"sampled_at"`
		Baseline  struct{ Symbol string }
		Screening struct {
			Status   string
			Selected struct{ Symbol string }
		}
		Quotes []struct {
			Loss string `json:"quoted_roundtrip_loss_bps"`
			Buy  struct{ Status string }
			Sell struct{ Status string }
		}
	}
	var before sample
	for before.SampledAt.IsZero() {
		windows, err := journal.RecentShadowWindows(ctx, fixtureOwner, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(windows) == 1 {
			if err := json.Unmarshal(windows[0].Before, &before); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case err := <-done:
			t.Fatalf("observation stopped before research completion: %v", err)
		case <-ctx.Done():
			t.Fatal("before observation did not become durable")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if before.Baseline.Symbol != "NVDA" || before.Screening.Status != "selected" || before.Screening.Selected.Symbol != "AAPL" || len(before.Quotes) != 2 {
		t.Fatalf("unexpected archived comparison: %+v", before)
	}
	completed := time.Now().UTC()
	result <- jupiter_autotrade.ResearchPoll{Status: "completed", Action: "HOLD", DecisionID: "fixture", CompletedAt: completed}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := journal.ObserveShadow(ctx, market, job, root, profiles, budget, result, nil); err != nil {
		t.Fatal(err)
	}
	windows, err := journal.RecentShadowWindows(ctx, fixtureOwner, nil)
	if err != nil || len(windows) != 1 || windows[0].JobID != job.ID || calls.Load() != 8 {
		t.Fatalf("unexpected observation or duplicate quote calls: rows=%d, calls=%d, err=%v", len(windows), calls.Load(), err)
	}
	var after struct {
		sample
		Status    string    `json:"research_status"`
		Completed time.Time `json:"research_completed_at"`
		Timely    bool      `json:"before_sample_preceded_completion"`
	}
	if err := json.Unmarshal(windows[0].After, &after); err != nil {
		t.Fatal(err)
	}
	if after.Status != "completed" || !after.Timely || !after.Completed.Equal(completed) ||
		len(after.Quotes) != 2 || after.Quotes[1].Loss != "100.0000" || after.SampledAt.Before(completed) {
		t.Fatalf("unexpected post-research quotes: %+v", after)
	}
	if older, err := journal.RecentShadowWindows(ctx, fixtureOwner, &job.Slot); err != nil || len(older) != 0 {
		t.Fatalf("exclusive pagination returned the cursor slot: %+v %v", older, err)
	}

	held, heldRoot, heldProfiles := shadowResearchJob(t, at.Add(-time.Hour), 100_000_000)
	result <- jupiter_autotrade.ResearchPoll{Status: "failed"}
	if err := journal.ObserveShadow(ctx, market, held, heldRoot, heldProfiles, budget, result, nil); err != nil {
		t.Fatal(err)
	}
	older, err := journal.RecentShadowWindows(ctx, fixtureOwner, &job.Slot)
	if err != nil || len(older) != 1 || calls.Load() != 9 {
		t.Fatalf("failed research should retain one pre-result quote attempt: %+v %v", older, err)
	}
	var heldBefore sample
	if err := json.Unmarshal(older[0].Before, &heldBefore); err != nil {
		t.Fatal(err)
	}
	if heldBefore.Screening.Status != "review_held_position" || heldBefore.Screening.Selected.Symbol != "NVDA" ||
		len(heldBefore.Quotes) != 1 || heldBefore.Quotes[0].Buy.Status != "rate_limited" ||
		heldBefore.Quotes[0].Sell.Status != "no_buy_quote" {
		t.Fatalf("wrong observation when provider is rate limited: %+v", heldBefore)
	}

	config, err := json.Marshal(map[string]any{
		"schema_version": "1", "owner": fixtureOwner, "archive_root": root, "market_input_ref": "market.json",
		"max_archive_age": "1h", "identity": map[string]any{"instrument_id": jupiter_autotrade.ResearchInstrumentID},
		"buy":  map[string]string{"owner": fixtureOwner, "output_mint": nvdaMint},
		"sell": map[string]string{"owner": fixtureOwner, "input_mint": nvdaMint},
	})
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(root, "settings.json")
	if err := os.WriteFile(configPath, config, 0600); err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, buildCommand(t, "jupiter-autotrade"), []string{
		"TRADINGBOT_JUPITER_AUTOTRADE_CONFIG=" + configPath, "TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL=" + dsn,
	}, "--shadow-observations", job.Slot.Format(time.RFC3339))
	var exported jupiter_autotrade.ShadowWindow
	if err != nil || json.Unmarshal(output, &exported) != nil || exported.JobID != held.ID {
		t.Fatalf("shadow CLI export did not honor the cursor: %s (%v)", output, err)
	}
	summaryOutput, err := runCommand(t, buildCommand(t, "jupiter-autotrade"), []string{
		"TRADINGBOT_JUPITER_AUTOTRADE_CONFIG=" + configPath, "TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL=" + dsn,
	}, "--shadow-summary", job.Slot.Format(time.RFC3339))
	var summary jupiter_autotrade.ShadowSummary
	if err != nil || json.Unmarshal(summaryOutput, &summary) != nil || summary.Windows != 1 ||
		summary.Scope != "indicative_opportunities" || summary.LastSlot == nil || !summary.LastSlot.Equal(held.Slot) {
		t.Fatalf("shadow summary did not honor the cursor: %s (%v)", summaryOutput, err)
	}
}
