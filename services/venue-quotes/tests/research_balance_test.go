package tests

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
)

func TestResearchSourceSendsEntirePublishedWatchlist(t *testing.T) {
	now := time.Date(2026, 12, 13, 18, 30, 0, 0, time.UTC)
	root := t.TempDir()
	pin := func(name string, value any) jupiter_autotrade.ResearchReference {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return jupiter_autotrade.ResearchReference{Ref: name, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
	}
	scope := &jupiter_autotrade.ResearchScope{WatchlistRevision: 28}
	var entries, records []map[string]any
	var symbols []string
	reports := make(map[string]map[string]string)
	evidence := make(map[string]string)
	var intents []map[string]any
	for i := 0; i < 30; i++ {
		symbol := fmt.Sprintf("TEST%02d", i)
		if i == 29 {
			symbol = "NVDA"
		}
		identity := "fixture-" + strings.ToLower(symbol)
		binding := jupiter_autotrade.ResearchSecurityBinding{Symbol: symbol, SecurityID: identity}
		scope.Securities = append(scope.Securities, binding)
		symbols = append(symbols, symbol)
		entry := map[string]any{
			"symbol": symbol, "security_id": identity, "available_at": now, "effective_at": now,
			"record_providers": []string{"fixture"},
		}
		if symbol == "NVDA" {
			entry["instrument"] = map[string]any{
				"instrument_id": jupiter_autotrade.ResearchInstrumentID, "registry_version": "fixture-v1", "decimals": 8,
			}
		}
		entries = append(entries, entry)
		records = append(records, map[string]any{
			"kind": "bar", "symbol": symbol, "provider": "fixture", "record_id": "bar", "revision": 1,
			"event_time": now, "available_at": now, "ingested_at": now,
			"payload": map[string]any{"price_usd": "100", "security_id": identity},
		})
		reports[symbol] = make(map[string]string)
		for _, kind := range []string{"market_report", "news_report", "fundamentals_report"} {
			report := symbol + " " + kind
			reports[symbol][kind] = report
			evidence[symbol+":"+kind] = fmt.Sprintf("%x", sha256.Sum256([]byte(report)))
		}
		action, notional := "HOLD", "0"
		if symbol == "NVDA" || i == 0 {
			action, notional = "BUY", "10"
		}
		if symbol == "NVDA" {
			notional = "11990"
		}
		intents = append(intents, map[string]any{
			"symbol": symbol, "action": action, "notional_usd": notional,
			"confidence": 0.6, "expected_return_pct": 5, "horizon": map[string]int{"min_hours": 1, "max_hours": 24},
			"thesis": []string{"fixture thesis"}, "invalidation_conditions": []string{"fixture invalidation"},
			"evidence_ids": []string{symbol + ":market_report"}, "max_execution_cost_bps": 50,
			"decision_id": fmt.Sprintf("00000000-0000-4000-8000-%012d", i),
		})
	}
	registry := pin("registry.json", map[string]any{"schema_version": "0.1", "universe_provider": "fixture", "entries": entries})
	archive := pin("market.json", map[string]any{"schema_version": "0.2", "source_mode": "local_archive", "records": records})
	config := jupiter_autotrade.ResearchConfig{ArchiveRoot: root, DataManifest: archive, IdentityRegistry: registry,
		InstrumentID: jupiter_autotrade.ResearchInstrumentID, SecurityID: "fixture-nvda", PolicyVersion: "fixture-v1",
		MaxPositionPct: "1", MaxMarkAge: time.Minute, MaxArchiveAge: time.Hour, Scope: scope}
	wallet := jupiter_autotrade.ResearchSnapshot{Owner: "So11111111111111111111111111111111111111112",
		SnapshotSHA256: strings.Repeat("a", 64), AsOf: now, Slot: now, MarkObservedAt: now,
		USDC: 12_500_000_000, ReservedUSDC: 500_000_000, USDCUSD: "1", MarkUSD: "100"}
	job, err := jupiter_autotrade.BuildResearchJob(config, wallet)
	if err != nil || !slices.Equal(job.Request.RequestedSymbols, symbols) || job.ExecutionSymbol != "NVDA" {
		t.Fatalf("published watchlist was not preserved: %v, %v", job.Request.RequestedSymbols, err)
	}
	config.DataManifest = pin("incomplete.json", map[string]any{
		"schema_version": "0.2", "source_mode": "local_archive", "records": records[1:],
	})
	if _, err := jupiter_autotrade.BuildResearchJob(config, wallet); err == nil || !strings.Contains(err.Error(), symbols[0]) {
		t.Fatalf("missing market data did not reject the entire batch: %v", err)
	}
	lookup := "/v1/research/jobs/" + job.ID
	completed := now.Add(time.Second)
	provenance := map[string]any{
		"job_id": job.ID, "attempt": 1, "policy_version": job.Request.PolicyVersion, "data_manifest": archive,
		"identity_registry": registry, "security_bindings": scope.Securities, "worker_version": "fixture-worker",
		"upstream_version": "fixture-engine", "upstream_sha": strings.Repeat("b", 40), "config_sha256": strings.Repeat("c", 64),
		"model_id": "fixture-model", "model_provider": "chatgpt", "archive_source_mode": "local_archive",
		"projected_snapshot_sha256": strings.Repeat("d", 64),
	}
	var partial, overBudget atomic.Bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/research/jobs":
			var request struct {
				Symbols  []string                                    `json:"requested_symbols"`
				Bindings []jupiter_autotrade.ResearchSecurityBinding `json:"security_bindings"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil || !slices.Equal(symbols, request.Symbols) ||
				!slices.Equal(scope.Securities, request.Bindings) {
				t.Error("Trading API received an incomplete or reordered watchlist")
				http.Error(w, "incomplete watchlist", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fallthrough
		case r.Method == http.MethodGet && r.URL.Path == lookup:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": job.ID, "status": "completed", "created_at": now, "request": job.Request,
			})
		case r.Method == http.MethodGet && r.URL.Path == lookup+"/result":
			batchIntents := intents
			if partial.Load() {
				batchIntents = intents[1:]
			}
			if overBudget.Load() {
				batchIntents = slices.Clone(intents)
				batchIntents[29] = maps.Clone(intents[29])
				batchIntents[29]["notional_usd"] = "12000.00000001"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": job.ID, "status": "completed", "attempt": 1, "completed_at": completed,
				"result": map[string]any{
					"result_schema_version": "0.4", "reports": reports,
					"batch": map[string]any{
						"schema_version": "0.1", "execution_mode": "research", "run_id": "00000000-0000-4000-8000-000000000001",
						"portfolio_snapshot_id": job.Request.Portfolio.ID, "as_of": now, "created_at": now, "expires_at": now.Add(time.Minute),
						"intents": batchIntents, "evidence_hashes": evidence,
					},
					"metadata": map[string]any{
						"source_mode": "prepared_archive_research", "alpha_measured": false, "intraday_pit_verified": false,
						"llm_calls": 1, "input_tokens": 1, "output_tokens": 1, "missing_usage_calls": 0, "usd_cost": nil,
						"provenance": provenance,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(api.Close)
	source, err := jupiter_autotrade.NewResearchSource(api.URL, strings.Repeat("e", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Start(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	result, err := source.Result(t.Context(), job, completed, time.Minute)
	if err != nil || result.Signal == nil || result.Signal.RawAmount != "11990000000" || result.DecisionID != intents[29]["decision_id"] {
		t.Fatalf("did not preserve the authorized execution candidate: %+v, %v", result, err)
	}
	if len(result.Decisions) != 30 || result.Decisions[0].Symbol != "TEST00" ||
		result.Decisions[0].Action != "BUY" || result.Decisions[0].BuyUSDC != 10_000_000 ||
		result.Decisions[0].ExpectedReturnPct != "5" {
		t.Fatalf("missing alternative from the validated batch: %+v", result.Decisions)
	}
	partial.Store(true)
	if _, err := source.Result(t.Context(), job, completed, time.Minute); !errors.Is(err, jupiter_autotrade.ErrResearchResultInvalid) {
		t.Fatalf("accepted partial watchlist result: %v", err)
	}
	partial.Store(false)
	overBudget.Store(true)
	if _, err := source.Result(t.Context(), job, completed, time.Minute); !errors.Is(err, jupiter_autotrade.ErrResearchResultInvalid) {
		t.Fatalf("accepted a purchase above the free balance: %v", err)
	}
}

func TestResearchJobUsesFreshWalletCashAndReservations(t *testing.T) {
	now := time.Date(2026, 12, 7, 18, 30, 0, 0, time.UTC)
	root := t.TempDir()
	write := func(name string, value any) jupiter_autotrade.ResearchReference {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return jupiter_autotrade.ResearchReference{Ref: name, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
	}
	const security = "fixture-nvda"
	const instrument = jupiter_autotrade.ResearchInstrumentID
	registry := write("registry.json", map[string]any{
		"schema_version": "0.1", "universe_provider": "fixture", "entries": []map[string]any{{
			"symbol": "NVDA", "security_id": security, "available_at": now, "effective_at": now,
			"record_providers": []string{"fixture"},
			"instrument":       map[string]any{"instrument_id": instrument, "registry_version": "fixture-v1", "decimals": 8},
		}},
	})
	archive := write("market.json", map[string]any{
		"schema_version": "0.2", "source_mode": "local_archive", "records": []map[string]any{{
			"kind": "bar", "symbol": "NVDA", "provider": "fixture", "record_id": "bar", "revision": 1,
			"event_time": now, "available_at": now, "ingested_at": now,
			"payload": map[string]any{"price_usd": "100", "security_id": security},
		}},
	})
	config := jupiter_autotrade.ResearchConfig{ArchiveRoot: root, DataManifest: archive, IdentityRegistry: registry,
		InstrumentID: instrument, SecurityID: security, PolicyVersion: "fixture-v1", MaxPositionPct: "1",
		MaxMarkAge: time.Minute, MaxArchiveAge: time.Hour,
		Scope: &jupiter_autotrade.ResearchScope{WatchlistRevision: 1,
			Securities: []jupiter_autotrade.ResearchSecurityBinding{{Symbol: "NVDA", SecurityID: security}}}}
	wallet := jupiter_autotrade.ResearchSnapshot{Owner: "So11111111111111111111111111111111111111112",
		SnapshotSHA256: strings.Repeat("a", 64), AsOf: now, Slot: now, MarkObservedAt: now,
		USDC: 89_776_119, ReservedUSDC: 10_000_000, USDCUSD: "0.999999999", MarkUSD: "100"}
	first, err := jupiter_autotrade.BuildResearchJob(config, wallet)
	if err != nil {
		t.Fatal(err)
	}
	if got := first.Request.Portfolio; got.Cash != "89.77611891" || got.ReservedCash != "9.99999999" {
		t.Fatalf("incorrect wallet cash or reservation: %+v", got)
	}
	submitted, err := json.Marshal(first.Request)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != "/v1/research/jobs" || !bytes.Equal(body, submitted) {
			t.Errorf("unexpected research request: %s %s, %v", r.Method, r.URL.Path, err)
			http.Error(w, "unexpected research request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job_id": first.ID, "status": "queued", "created_at": now, "request": first.Request,
		})
	}))
	t.Cleanup(api.Close)
	source, err := jupiter_autotrade.NewResearchSource(api.URL, strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Start(t.Context(), first); err != nil {
		t.Fatalf("submit wallet-funded research job: %v", err)
	}
	wallet.USDC += 20_000_000
	wallet.Slot = now.Add(time.Second)
	wallet.AsOf = wallet.Slot
	second, err := jupiter_autotrade.BuildResearchJob(config, wallet)
	if err != nil || second.Request.Portfolio.Cash != "109.77611889" || second.Request.Portfolio.ID == first.Request.Portfolio.ID {
		t.Fatalf("deposit did not change next research snapshot: %+v, %v", second.Request.Portfolio, err)
	}
	wallet.ReservedUSDC = wallet.USDC + 1
	if _, err := jupiter_autotrade.BuildResearchJob(config, wallet); err == nil {
		t.Fatal("accepted reservations that exceed the wallet balance")
	}
}
