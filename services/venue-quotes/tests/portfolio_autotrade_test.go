package tests

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestPortfolioAutotradeUsesModelDecision(t *testing.T) {
	for _, scenario := range []struct {
		name string
		nvda string
		aapl string
		want string
		held string
	}{
		{"model_buys_non_anchor_asset", "HOLD", "BUY", "pending", "0"},
		{"model_keeps_cash", "HOLD", "HOLD", "hold", "0"},
		{"multiple_orders_rejected", "BUY", "BUY", "research_unavailable", "0"},
		{"model_schedules_held_position_review", "HOLD", "HOLD", "hold", "500"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Microsecond)
			_, _, profiles := shadowResearchJob(t, now, 0)
			mints := []string{nvdaMint, shadowAppleMint}
			owner := solana.MustPublicKeyFromBase58(fixtureOwner)
			ata := func(mint string, program solana.PublicKey, decimals uint8, amount string) solana_balance.TokenAccount {
				t.Helper()
				address, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, solana.MustPublicKeyFromBase58(mint), program)
				if err != nil {
					t.Fatal(err)
				}
				return solana_balance.TokenAccount{Address: address.String(), Mint: mint, Decimals: decimals, AmountRaw: amount, State: "initialized"}
			}
			snapshot := solana_balance.Snapshot{Owner: fixtureOwner, Network: quotes.SolanaMainnet, Commitment: "finalized", ObservedAt: now,
				Native: solana_balance.NativeSnapshot{Slot: 40, AmountLamports: "30000000"},
				TokenPrograms: []solana_balance.TokenProgramSnapshot{
					{ProgramID: solana.TokenProgramID.String(), Slot: 40,
						Accounts: []solana_balance.TokenAccount{ata(usdcMint, solana.TokenProgramID, 6, "100000000")}},
					{ProgramID: solana.Token2022ProgramID.String(), Slot: 40,
						Accounts: []solana_balance.TokenAccount{
							ata(nvdaMint, solana.Token2022ProgramID, 8, scenario.held), ata(shadowAppleMint, solana.Token2022ProgramID, 8, "0"),
						}},
				}}
			wallet, err := jupiter_autotrade.PortfolioWallet(snapshot, mints)
			if err != nil || wallet.AssetMint != nvdaMint {
				t.Fatalf("unexpected input projection: %+v %v", wallet, err)
			}
			config := profiles[0]
			config.TradableMints = mints
			slot := now.Truncate(time.Hour).Add(-time.Hour)
			mark := ""
			if wallet.NVDAx != 0 {
				mark = "100"
			}
			job, err := jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
				Owner: wallet.Owner, SnapshotSHA256: wallet.SnapshotSHA256, Slot: slot, AsOf: now,
				MarkObservedAt: now, USDC: wallet.USDC, USDCUSD: "1", MarkUSD: mark, NVDAx: wallet.NVDAx,
			})
			if err != nil {
				t.Fatal(err)
			}
			api := portfolioChoiceAPI(t, job, now, []string{scenario.nvda, scenario.aapl})
			source, err := jupiter_autotrade.NewResearchSource(api.URL, strings.Repeat("a", 64))
			if err != nil {
				t.Fatal(err)
			}
			dsn := fixtureJournalURL(t)
			if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
				t.Fatal(err)
			}
			journal, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(journal.Close)
			executor := &portfolioChoiceExecutor{}
			reads := 0
			readWallet := func(context.Context) (jupiter_autotrade.Wallet, error) {
				snapshot.ObservedAt = time.Now().UTC()
				return jupiter_autotrade.PortfolioWallet(snapshot, mints)
			}
			evaluate := func(ctx context.Context, _ time.Time, _ jupiter_autotrade.Wallet) (jupiter_autotrade.Signal, error) {
				reads++
				if err := source.Start(ctx, job); err != nil {
					return jupiter_autotrade.Signal{}, err
				}
				poll, err := source.Result(ctx, job, time.Now().UTC(), time.Minute)
				if err != nil {
					return jupiter_autotrade.Signal{}, err
				}
				if poll.Signal == nil {
					return jupiter_autotrade.Signal{}, errors.New("missing signal")
				}
				return *poll.Signal, nil
			}
			runner, err := jupiter_autotrade.NewRunner(wallet.Owner, readWallet, evaluate, journal, executor)
			if err != nil {
				t.Fatal(err)
			}
			var settlement *jupiter_execution.Postgres
			if wallet.NVDAx > 0 {
				settlement = openJournal(t, ctx, fixtureJournalURL(t))
				t.Cleanup(settlement.Close)
				runner.EnablePositionReviews(journal, settlement)
			}
			status, err := runner.Tick(ctx, slot)
			if status != scenario.want {
				t.Fatalf("got %s, expected %s (%v)", status, scenario.want, err)
			}
			attempt, pending, err := journal.Pending(ctx, wallet.Owner)
			if err != nil || pending != (scenario.want == "pending") {
				t.Fatalf("unexpected journal state: %+v %v", attempt, err)
			}
			if pending && (attempt.Trade != executor.trade || attempt.AssetMint != shadowAppleMint ||
				attempt.Side != "BUY" || attempt.RawAmount != "12345678" || attempt.ReviewAfterHours != 48) {
				t.Fatalf("execution lost the model's decision: %+v", attempt)
			}
			if !pending && executor.trade.AssetMint != "" {
				t.Fatalf("unexpected order: %+v", executor.trade)
			}
			if settlement != nil {
				restarted, err := jupiter_autotrade.NewRunner(wallet.Owner, readWallet, evaluate, journal, executor)
				if err != nil {
					t.Fatal(err)
				}
				restarted.EnablePositionReviews(journal, settlement)
				status, err := restarted.Tick(ctx, slot.Add(time.Hour))
				if err != nil || status != "review_scheduled" || reads != 1 {
					t.Fatalf("stored review did not prevent a second call: %s (%v), calls %d", status, err, reads)
				}
			}
		})
	}
}

func TestPortfolioResearchIncludesPaperWithoutApprovedRoute(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	_, _, profiles := shadowResearchJob(t, now, 0)
	config := profiles[0]
	config.TradableMints = []string{nvdaMint, ""}
	job, err := jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
		Owner: fixtureOwner, SnapshotSHA256: strings.Repeat("d", 64), Slot: now.Truncate(time.Hour).Add(-time.Hour),
		AsOf: now, MarkObservedAt: now, USDC: 100000000, USDCUSD: "1",
	})
	if err != nil {
		t.Fatal(err)
	}
	api := portfolioChoiceAPI(t, job, now, []string{"HOLD", "BUY"})
	source, err := jupiter_autotrade.NewResearchSource(api.URL, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Start(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	poll, err := source.Result(t.Context(), job, now.Add(time.Second), time.Minute)
	if err != nil || poll.Signal != nil || len(poll.Decisions) != 2 || poll.Decisions[1].Symbol != "AAPL" ||
		poll.Decisions[1].Action != "BUY" || !poll.Decisions[1].RouteUnavailable {
		t.Fatalf("expected the full research result with no execution signal: %+v, %v", poll, err)
	}
}

func portfolioChoiceAPI(t *testing.T, job jupiter_autotrade.ResearchJob, now time.Time, actions []string,
	followUps ...map[string]*jupiter_autotrade.FollowUpPlan) *httptest.Server {
	t.Helper()
	var plans map[string]*jupiter_autotrade.FollowUpPlan
	if len(followUps) != 0 {
		plans = followUps[0]
	}
	return portfolioChoiceAPIWithModel(t, job, now, actions, plans, nil)
}

func portfolioChoiceAPIWithModel(t *testing.T, job jupiter_autotrade.ResearchJob, now time.Time, actions []string,
	plans map[string]*jupiter_autotrade.FollowUpPlan, watches map[string]jupiter_autotrade.HoldWatch) *httptest.Server {
	t.Helper()
	reports := make(map[string]map[string]string)
	evidence := make(map[string]string)
	intents := make([]map[string]any, 0, len(actions))
	for i, symbol := range job.Request.RequestedSymbols {
		reports[symbol] = make(map[string]string)
		for _, kind := range []string{"market_report", "news_report", "fundamentals_report"} {
			report := symbol + " " + kind
			reports[symbol][kind] = report
			evidence[symbol+":"+kind] = fmt.Sprintf("%x", sha256.Sum256([]byte(report)))
		}
		notional := "0"
		horizon := map[string]int{"min_hours": 20, "max_hours": 96}
		if actions[i] == "BUY" {
			notional = "12.345678"
			horizon["review_after_hours"] = 48
		}
		if actions[i] == "HOLD" && i == 0 && len(job.Request.Portfolio.Positions) != 0 {
			horizon["review_after_hours"] = 24
		}
		intent := map[string]any{"symbol": symbol, "action": actions[i], "notional_usd": notional,
			"horizon": horizon, "confidence": 0.6, "expected_return_pct": 5,
			"thesis": []string{"fixture thesis"}, "invalidation_conditions": []string{"fixture invalidation"},
			"evidence_ids": []string{symbol + ":market_report"}, "max_execution_cost_bps": 50,
			"decision_id": fmt.Sprintf("00000000-0000-4000-8000-%012d", i+2)}
		if plan := plans[symbol]; plan != nil {
			intent["follow_up"] = plan
		}
		if watch, ranked := watches[symbol]; ranked {
			intent["hold_watch"] = watch
		}
		intents = append(intents, intent)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/research/jobs":
			if r.Method != http.MethodPost {
				t.Errorf("unexpected method %s", r.Method)
			}
			var request struct {
				Strategy string   `json:"strategy_profile"`
				Symbols  []string `json:"requested_symbols"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil ||
				request.Strategy != "jupiter_portfolio_v1" ||
				strings.Join(request.Symbols, ",") != strings.Join(job.Request.RequestedSymbols, ",") {
				t.Errorf("unexpected portfolio selection request: %+v", request)
				http.Error(w, "bad fixture request", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			fallthrough
		case "/v1/research/jobs/" + job.ID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": job.ID, "status": "completed", "created_at": now, "request": job.Request,
			})
		case "/v1/research/jobs/" + job.ID + "/result":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"job_id": job.ID, "status": "completed", "attempt": 1, "completed_at": now,
				"result": map[string]any{
					"result_schema_version": "0.4", "reports": reports,
					"batch": map[string]any{
						"schema_version": "0.1", "execution_mode": "research", "run_id": "00000000-0000-4000-8000-000000000001",
						"portfolio_snapshot_id": job.Request.Portfolio.ID, "as_of": job.Request.Portfolio.AsOf, "created_at": now, "expires_at": now.Add(time.Minute),
						"intents": intents, "evidence_hashes": evidence,
					},
					"metadata": map[string]any{
						"source_mode": "prepared_archive_research", "alpha_measured": false, "intraday_pit_verified": false,
						"llm_calls": 1, "input_tokens": 1, "output_tokens": 1, "missing_usage_calls": 0, "usd_cost": nil,
						"provenance": map[string]any{
							"job_id": job.ID, "attempt": 1, "policy_version": job.Request.PolicyVersion,
							"data_manifest": job.Request.DataManifest, "identity_registry": job.Request.IdentityRegistry,
							"security_bindings": job.Request.Bindings, "worker_version": "fixture-worker",
							"upstream_version": "fixture-engine", "upstream_sha": strings.Repeat("b", 40), "config_sha256": strings.Repeat("c", 64),
							"model_id": "fixture-model", "model_provider": "chatgpt", "archive_source_mode": "local_archive",
							"projected_snapshot_sha256": strings.Repeat("d", 64),
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

type portfolioChoiceExecutor struct {
	trade jupiter_autotrade.Trade
}

func (e *portfolioChoiceExecutor) Prepare(_ context.Context, trade jupiter_autotrade.Trade) (jupiter_execution.Request, error) {
	e.trade = trade
	return jupiter_execution.Request{}, errors.New("fixture stops before signing")
}

func (e *portfolioChoiceExecutor) Submit(context.Context, jupiter_execution.Request) error {
	panic("unexpected submission in portfolio selection test")
}

func (e *portfolioChoiceExecutor) Reconcile(context.Context, jupiter_autotrade.Trade, string) (string, error) {
	panic("unexpected reconciliation in portfolio selection test")
}
