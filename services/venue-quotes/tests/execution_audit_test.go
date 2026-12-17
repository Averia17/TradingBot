package tests

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestExecutionAuditFinalizedFill(t *testing.T) {
	for _, test := range []struct {
		name        string
		probeAmount string
		boundToMint bool
		afterSubmit bool
		quoteStatus string
		returnBPS   string
	}{
		{"exact_quote", "20", false, false, "matched_indicative", "-1666.6667"},
		{"different_size", "21", false, false, "size_mismatch", ""},
		{"quote_after_submission", "20", false, true, "quote_after_submission_claim", ""},
		{"exact_model_order_and_review", "21", true, false, "matched_indicative", "-1666.6667"},
	} {
		t.Run(test.name, func(t *testing.T) {
			accountDSN, executionDSN := fixtureJournalURL(t), fixtureJournalURL(t)
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			swap := newExecutionSwap(t, true)
			owner := swap.approval.Owner
			if err := jupiter_autotrade.MigratePostgres(ctx, accountDSN); err != nil {
				t.Fatal(err)
			}
			accounts, err := jupiter_autotrade.OpenPostgres(ctx, accountDSN)
			if err != nil {
				t.Fatal(err)
			}
			defer accounts.Close()
			var finalized atomic.Bool
			rpc := mockRPC(t, swap.rpcResponse(t, &finalized, false, func() string { return `"` + swap.signature + `"` }))
			server, _ := setupExecution(t, executionDSN, swap, startHTTP(t, noProviderCalls(t)), rpc)
			execution, err := jupiter_execution.OpenPostgres(ctx, executionDSN)
			if err != nil {
				t.Fatal(err)
			}
			defer execution.Close()

			instant := time.Now().UTC().Truncate(time.Microsecond)
			_, root, profiles := shadowResearchJob(t, instant, 0)
			job, err := jupiter_autotrade.BuildResearchJob(profiles[0], jupiter_autotrade.ResearchSnapshot{
				Owner: owner, SnapshotSHA256: strings.Repeat("a", 64),
				AsOf: instant, Slot: instant.Truncate(time.Hour), MarkObservedAt: instant,
				USDC: 100_000_000, USDCUSD: "1", MarkUSD: "100",
			})
			if err != nil {
				t.Fatal(err)
			}
			const decision = "00000000-0000-4000-8000-000000000022"
			results := make(chan jupiter_autotrade.ResearchPoll, 1)
			completed := time.Now().UTC()
			result := jupiter_autotrade.ResearchPoll{Status: "completed", DecisionID: decision, Action: "BUY", CompletedAt: completed}
			if test.boundToMint {
				result.Signal = &jupiter_autotrade.Signal{AssetMint: nvdaMint, RawAmount: "20", Side: "BUY"}
				result.ExecutionWalletSHA = strings.Repeat("b", 64)
			}
			results <- result
			market := shadowFixtureMarket(func(_ context.Context, request quotes.Request) (quotes.Observation, error) {
				return shadowExitTestQuote(request, time.Now().UTC(), "30"), nil
			})
			observe := func() {
				t.Helper()
				if err := accounts.ObserveShadow(ctx, market, job, root, profiles, test.probeAmount, results, nil); err != nil {
					t.Fatal(err)
				}
			}
			if !test.afterSubmit {
				observe()
			}
			trade := jupiter_autotrade.Trade{Owner: owner, Slot: job.Slot, DecisionID: decision, Side: "BUY",
				IntentID: swap.approval.IntentID, ReservationID: swap.approval.ReservationID, RawAmount: "20",
				ExpiresAt: completed.Add(time.Minute), WalletSHA256: job.SnapshotSHA256, MaxExecutionCostBPS: 50}
			if test.boundToMint {
				trade.AssetMint, trade.WalletSHA256 = nvdaMint, result.ExecutionWalletSHA
				trade.PositionBeforeRaw, trade.ReviewAfterHours = "0", 48
			}
			if claimed, err := accounts.Claim(ctx, trade); err != nil || !claimed {
				t.Fatalf("claim scheduler attempt: %v %v", claimed, err)
			}
			if err := accounts.RecordSignature(ctx, trade, swap.signature); err != nil {
				t.Fatal(err)
			}
			adapterCall[jupiter_execution.Receipt](t, ctx, server, http.MethodPost, executePath, swap.request(t, swap.approval), true, http.StatusAccepted)
			if test.afterSubmit {
				observe()
			}
			rows, err := accounts.ExecutionAudit(ctx, owner, nil, execution)
			if err != nil || len(rows) != 1 || rows[0].Outcome != "pending" || rows[0].FeeLamports != "" {
				t.Fatalf("pending receipt must not invent a fee or fill: %+v %v", rows, err)
			}
			finalized.Store(true)
			path := "/v1/swaps/attempts/" + trade.IntentID + "/settlement"
			adapterCall[solana_balance.Settlement](t, ctx, server, http.MethodGet, path, nil, true, http.StatusOK)
			if err := accounts.Finish(ctx, trade, jupiter_autotrade.OutcomeSettled); err != nil {
				t.Fatal(err)
			}
			rows, err = accounts.ExecutionAudit(ctx, owner, nil, execution)
			if err != nil || len(rows) != 1 {
				t.Fatalf("read finalized evidence: %+v %v", rows, err)
			}
			row := rows[0]
			if row.ProofStatus != "finalized_fill" || row.FeeLamports != "5000" || row.InputAmount != "20" ||
				row.OutputAmount != "25" || row.SignedMinOut != "25" || row.QuoteStatus != test.quoteStatus || row.OutputVsQuoteBPS != test.returnBPS {
				t.Fatalf("unexpected execution audit: %+v", row)
			}
			if test.boundToMint {
				if err := accounts.Finish(ctx, trade, jupiter_autotrade.OutcomeSettled); err != nil {
					t.Fatal(err)
				}
				assertAutomaticFillNotice(t, ctx, trade, accounts, execution)
				assertReviewAfterFinalizedBuy(t, ctx, trade, accounts, execution)
			}
		})
	}
}

func assertAutomaticFillNotice(t *testing.T, ctx context.Context, trade jupiter_autotrade.Trade,
	accounts *jupiter_autotrade.Postgres, execution *jupiter_execution.Postgres) {
	t.Helper()
	notices := make(chan [2]string, 2)
	worker, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- accounts.RunSettlementNotices(worker, execution, func(_ context.Context, intent, text string) error {
			notices <- [2]string{intent, text}
			return nil
		})
	}()
	defer func() {
		stop()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()
	select {
	case notice := <-notices:
		if notice[0] != trade.IntentID || !strings.Contains(notice[1], "Покупка исполнена · NVDAx") ||
			!strings.Contains(notice[1], "0.00002 USDC → 0.00000025 NVDAx") ||
			!strings.Contains(notice[1], "80.000000 USDC за NVDAx") ||
			!strings.Contains(notice[1], "0.000005 SOL") ||
			!strings.Contains(notice[1], "пересмотр через 48 ч.") {
			t.Fatalf("unexpected finalized trade notice: %q", notice)
		}
	case <-ctx.Done():
		t.Fatal("automatic settlement notice did not reach the outbox")
	}
}

func assertReviewAfterFinalizedBuy(t *testing.T, ctx context.Context, trade jupiter_autotrade.Trade,
	accounts *jupiter_autotrade.Postgres, execution *jupiter_execution.Postgres) {
	t.Helper()
	owner := solana.MustPublicKeyFromBase58(trade.Owner)
	ata := func(mint string, program solana.PublicKey, decimals uint8, amount string) solana_balance.TokenAccount {
		t.Helper()
		address, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, solana.MustPublicKeyFromBase58(mint), program)
		if err != nil {
			t.Fatal(err)
		}
		return solana_balance.TokenAccount{Address: address.String(), Mint: mint, Decimals: decimals, AmountRaw: amount, State: "initialized"}
	}
	holding := "25"
	evaluated := false
	runner, err := jupiter_autotrade.NewRunner(trade.Owner, func(context.Context) (jupiter_autotrade.Wallet, error) {
		snapshot := solana_balance.Snapshot{Owner: trade.Owner, Network: quotes.SolanaMainnet, Commitment: "finalized", ObservedAt: time.Now().UTC(),
			Native: solana_balance.NativeSnapshot{Slot: 40, AmountLamports: "30000000"},
			TokenPrograms: []solana_balance.TokenProgramSnapshot{
				{ProgramID: solana.TokenProgramID.String(), Slot: 40,
					Accounts: []solana_balance.TokenAccount{ata(usdcMint, solana.TokenProgramID, 6, "100000000")}},
				{ProgramID: solana.Token2022ProgramID.String(), Slot: 40,
					Accounts: []solana_balance.TokenAccount{ata(nvdaMint, solana.Token2022ProgramID, 8, holding)}},
			}}
		return jupiter_autotrade.WalletFromSnapshot(snapshot)
	}, func(context.Context, time.Time, jupiter_autotrade.Wallet) (jupiter_autotrade.Signal, error) {
		evaluated = true
		return jupiter_autotrade.Signal{}, jupiter_autotrade.ErrActionUnsupported
	}, accounts, &portfolioChoiceExecutor{})
	if err != nil {
		t.Fatal(err)
	}
	runner.EnablePositionReviews(accounts, execution)
	slot := time.Now().UTC().Truncate(time.Minute)
	if status, err := runner.Tick(ctx, slot); status != "review_scheduled" || err != nil || evaluated {
		t.Fatalf("review was not deferred for the confirmed holding: %s (%v)", status, err)
	}
	holding = "26"
	if status, err := runner.Tick(ctx, slot); status != "action_unsupported" || err != nil || !evaluated {
		t.Fatalf("changed balance did not trigger a new review: %s (%v)", status, err)
	}
}
