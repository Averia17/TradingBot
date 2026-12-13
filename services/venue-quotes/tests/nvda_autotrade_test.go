package tests

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_reservation_http"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestLocalSolanaScheduledNVDAxBuildRPCRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	runtime := loadNVDAxLocalRuntime(t, ctx)
	dsn := fixtureJournalURL(t)
	wallet, err := solana.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wallet)
	public, approver, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(approver)
	owner := wallet.PublicKey()
	chain, err := solana_balance.NewPinnedLoopback(runtime.endpoint, owner.String(), runtime.genesis)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.CloseIdleConnections)
	readWallet := func(ctx context.Context) (jupiter_autotrade.Wallet, error) {
		snapshot, err := chain.Balances(ctx, true)
		if err != nil {
			return jupiter_autotrade.Wallet{}, err
		}
		return jupiter_autotrade.WalletFromSnapshot(snapshot)
	}
	upstream := newNVDAxJupiterFixture(runtime, owner)
	upstream.routeInstructionFormat = jupiter_verify.NVDAxRouteV2Format
	build := nvdaBuildFixture{legacy: upstream, chain: chain}
	provider := httptest.NewServer(&build)
	t.Cleanup(provider.Close)
	api := newJupiterFixtureClient(t, provider)
	t.Cleanup(api.CloseIdleConnections)
	market, err := jupiter.NewBuildMarket(api, chain)
	if err != nil {
		t.Fatal(err)
	}
	manual, routes := nvdaLocalOwnerPolicyForTransport(t, ctx, chain, owner, jupiter_verify.NVDAxRouteV2Format, jupiter.SolanaRPCTransport)
	policy := allowFixtureAutomation(t, manual)
	accounts, err := jupiter_signing.OpenPinnedPostgresReservations(ctx, dsn, owner.String(), runtime.genesis)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(accounts.Close)
	bridge, err := jupiter_reservation_http.NewHandler(accounts, executorToken)
	if err != nil {
		t.Fatal(err)
	}
	bridgeHTTP := httptest.NewServer(bridge)
	t.Cleanup(bridgeHTTP.Close)
	reservations, err := jupiter_reservation_http.NewClient(bridgeHTTP.URL, executorToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reservations.CloseIdleConnections)
	var budget recordedBudget
	signer, err := jupiter_signing.NewAutomatic(chain, reservations, testKey(wallet), testKey(approver), policy, &budget)
	if err != nil {
		t.Fatal(err)
	}
	journal := openJournal(t, ctx, dsn)
	t.Cleanup(journal.Close)
	submission, err := jupiter_execution.NewRPC(journal, chain, owner.String(), policy.SHA256(), public)
	if err != nil {
		t.Fatal(err)
	}
	costChecks := 0
	checkCost := func(_ context.Context, trade jupiter_autotrade.Trade, prepared jupiter.PreparedSwap) error {
		costChecks++
		if trade.RawAmount != prepared.InAmount || prepared.SignatureFeeLamports != baseFeeLamports ||
			prepared.PriorityFeeLamports != "0" || prepared.RentFeeLamports != "0" {
			return errors.New("unexpected fixture fee or trade amount")
		}
		if trade.MaxExecutionCostBPS < 30 {
			return errors.New("fixture cost exceeds this recommendation's budget")
		}
		return nil
	}
	execution, err := jupiter_autotrade.NewExecution(policy, routes["BUY"], routes["SELL"], market, chain, accounts, signer, submission, public, checkCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	attempts, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(attempts.Close)
	evaluations := 0
	evaluate := func(_ context.Context, _ time.Time, wallet jupiter_autotrade.Wallet) (jupiter_autotrade.Signal, error) {
		evaluations++
		recommendation := jupiter_autotrade.Signal{ID: "scheduled-buy", Owner: wallet.Owner, SnapshotSHA256: wallet.SnapshotSHA256,
			Side: "BUY", RawAmount: "1000000", MaxExecutionCostBPS: 100, ExpiresAt: time.Now().UTC().Add(time.Minute)}
		if wallet.NVDAx > 0 {
			recommendation.ID, recommendation.Side = "scheduled-sell", "SELL"
			recommendation.RawAmount = strconv.FormatUint(wallet.NVDAx, 10)
		}
		return recommendation, nil
	}
	runner, err := jupiter_autotrade.NewRunner(owner.String(), readWallet, evaluate, attempts, execution)
	if err != nil {
		t.Fatal(err)
	}
	first := time.Now().UTC().Truncate(time.Minute).Add(-time.Minute)
	if status, err := runner.Tick(ctx, first); err != nil || status != "unfunded_or_uninitialized" || evaluations != 0 {
		t.Fatalf("unfunded scheduled occurrence tried to trade: %s (%v)", status, err)
	}
	fundNVDAxWallet(t, ctx, runtime, owner)
	funded, err := readWallet(ctx)
	if err != nil {
		t.Fatal(err)
	}
	rejected := jupiter_autotrade.Trade{Owner: owner.String(), DecisionID: "cost-rejected", Slot: first, Side: "BUY",
		WalletSHA256: funded.SnapshotSHA256, RawAmount: "1000000", MaxExecutionCostBPS: 1,
		IntentID: buyIntent, ReservationID: buyReservation, ExpiresAt: time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond)}
	if _, err := execution.Prepare(ctx, rejected); !errors.Is(err, jupiter_autotrade.ErrTradeRejected) {
		t.Fatalf("cost budget did not stop the verified candidate: %v", err)
	}
	if _, err := accounts.ActiveSwap(ctx, rejected.IntentID, rejected.ReservationID); !errors.Is(err, jupiter_signing.ErrReservation) {
		t.Fatalf("out-of-budget candidate created a reservation: %v", err)
	}
	trade := func(slot time.Time) solana_balance.Settlement {
		t.Helper()
		status, err := runner.Tick(ctx, slot)
		if err != nil || status != "pending" {
			if _, upstreamErr := upstream.results(); upstreamErr != nil {
				t.Logf("local Jupiter fixture: %v", upstreamErr)
			}
			t.Fatalf("scheduled trade did not reach a pending submission: %s (%v)", status, err)
		}
		attempt, exists, err := attempts.Pending(ctx, owner.String())
		if err != nil || !exists || attempt.Signature == "" {
			t.Fatalf("signed transaction was not persisted before reconciliation: %v", err)
		}
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		reconcileCtx, cancel := context.WithTimeout(ctx, 32*time.Second)
		defer cancel()
		for status == "pending" {
			select {
			case <-reconcileCtx.Done():
				t.Fatal("scheduled trade never reconciled")
			case <-ticker.C:
				status, err = runner.Tick(reconcileCtx, slot)
				if err != nil {
					t.Fatal(err)
				}
			}
		}
		if status != jupiter_autotrade.OutcomeSettled {
			t.Fatalf("unexpected scheduled trade outcome: %s", status)
		}
		receipt, err := submission.Receipt(ctx, attempt.IntentID)
		if err != nil || receipt.Signature != attempt.Signature || receipt.ExecutionTransport != jupiter.SolanaRPCTransport ||
			receipt.ChainStatus == nil || receipt.ChainStatus.State != "finalized_success" || receipt.ProviderRequestID != "" {
			t.Fatalf("scheduled direct RPC receipt did not match durable state: %v", err)
		}
		proof, err := submission.Settlement(ctx, attempt.IntentID)
		if err != nil {
			t.Fatal(err)
		}
		return proof
	}
	buy := trade(first)
	sell := trade(first.Add(time.Minute))
	if len(budget) != 2 || budget[0].InputMint != usdcMint || budget[0].InputAmount != buy.InputAmount ||
		budget[1].InputMint != nvdaMint || budget[1].InputAmount != sell.InputAmount ||
		budget[0].FeeLamports != buy.FeeLamports || budget[1].FeeLamports != sell.FeeLamports {
		t.Fatal("signer charged the wrong live amounts or fees to its independent budget")
	}
	if buy.InputAmount != "1000000" || sell.InputAmount != buy.OutputAmount || evaluations != 2 ||
		build.calls.Load() != 3 || costChecks != 3 {
		t.Fatal("scheduled SELL did not use only finalized BUY output or a duplicate was evaluated")
	}
	if providerSends, err := upstream.results(); providerSends != 0 || err != nil {
		t.Fatalf("scheduled flow hit the legacy Jupiter submit path: %v", err)
	}
	t.Logf("scheduled direct BUY slot %d: %s USDC -> %s NVDAx raw", buy.TransactionSlot, buy.InputAmount, buy.OutputAmount)
	t.Logf("scheduled direct SELL slot %d: %s raw USDC, total %d local lamports", sell.TransactionSlot, sell.OutputAmount,
		proofAmount(t, buy.FeeLamports)+proofAmount(t, sell.FeeLamports))
}

type recordedBudget []jupiter_signing.BudgetCharge

func (budget *recordedBudget) Charge(_ context.Context, _ jupiter_signing.AutomationBudget, charge jupiter_signing.BudgetCharge) error {
	*budget = append(*budget, charge)
	return nil
}

func allowFixtureAutomation(t *testing.T, manual nvdaOwnerPolicy) jupiter_signing.OwnerPolicy {
	t.Helper()
	var document jupiter_signing.OwnerPolicyDocument
	if err := json.Unmarshal(manual.raw, &document); err != nil {
		t.Fatal(err)
	}
	document.SchemaVersion, document.AllowAutomation = "3", true
	document.AutomationBudget = &jupiter_signing.AutomationBudget{
		MaximumTrades: 2, MaximumInputAmountByMint: map[string]string{usdcMint: "1000000", nvdaMint: "18446744073709551615"},
		MaximumTotalFeeLamports: "20000",
	}
	canonical, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	public, authority, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(authority)
	policy, err := jupiter_signing.VerifyOwnerPolicy(canonical,
		ed25519.Sign(authority, jupiter_signing.OwnerPolicyMessage(canonical)), public, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return policy
}
