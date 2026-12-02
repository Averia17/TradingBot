package tests

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_http"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	buyIntent       = "7c4d4963-94e7-498b-8869-4e46feacbdd0"
	buyReservation  = "df9b434e-de61-4b39-aae6-8848c582702f"
	sellIntent      = "0bff9408-627d-4e44-8a9d-2051724ac624"
	sellReservation = "c48acacc-476a-445d-ad3c-c8cd157519e3"
)

func TestLocalSolanaJupiterHTTPRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	runtime := loadLocalRuntime(t, ctx)
	dsn := fixtureJournalURL(t)
	wallet, err := solana.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clear(wallet) })
	approverPublic, approverPrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clear(approverPrivate) })
	owner := wallet.PublicKey()
	runtime.fundWallet(t, ctx, owner)
	ownerPolicy := localOwnerPolicy(t, owner)
	reservations, err := jupiter_signing.OpenPinnedPostgresReservations(ctx, dsn, owner.String(), runtime.genesis)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reservations.Close)

	upstream := &jupiterFixture{runtime: runtime, owner: owner, approved: make(map[string]upstreamExecute)}
	upstreamHTTP := httptest.NewServer(upstream)
	t.Cleanup(upstreamHTTP.Close)
	start := func() (*httptest.Server, *solana_balance.Client, func()) {
		t.Helper()
		return startAdapter(t, ctx, dsn, runtime, owner.String(), ownerPolicy.SHA256(), approverPublic, upstreamHTTP)
	}
	server, chain, stop := start()
	initial := balances(t, ctx, server)
	if initial != (walletBalance{sol: 1_000_000_000, usdc: 10_000_000}) {
		t.Fatalf("local runtime did not provision the ephemeral wallet: %+v", initial)
	}

	buy := buyLeg(1_000_000)
	buyApproval := prepareAndApprove(t, ctx, server, chain, upstream, buy, wallet, approverPrivate, ownerPolicy, reservations, buyIntent, buyReservation)
	adapterCall[struct{}](t, ctx, server, http.MethodPost, "/v1/swaps/execute", buyApproval, false, http.StatusUnauthorized)
	buyReceipt := submit(t, ctx, server, buyApproval, buyIntent, buyReservation)
	stop()
	server, chain, _ = start()
	if replay := submit(t, ctx, server, buyApproval, buyIntent, buyReservation); replay.Signature != buyReceipt.Signature ||
		!replay.ClaimedAt.Equal(buyReceipt.ClaimedAt) {
		t.Fatal("restart did not replay the original durable BUY attempt")
	}
	buyProof := waitSettlement(t, ctx, server, upstream, runtime, buyReceipt, buyApproval.SignedTransaction, raydiumProgram)
	buyOutput := proofAmount(t, buyProof.OutputAmount)
	if buyProof.InputAmount != rawAmount(buy.input) || buyOutput < proofAmount(t, buy.minimumOutput()) ||
		buyProof.FeeLamports != baseFeeLamports || buyOutput > maxFixtureInput {
		t.Fatalf("unexpected local BUY settlement: %+v", buyProof)
	}
	afterBuy := balances(t, ctx, server)
	if afterBuy != (walletBalance{sol: 999_995_000, usdc: initial.usdc - buy.input, usdt: buyOutput}) {
		t.Fatalf("BUY proof disagrees with local wallet: %+v", afterBuy)
	}
	reconcileReservation(t, ctx, server, reservations, buyIntent, buyReservation)

	sell := sellLeg(buyOutput)
	sellApproval := prepareAndApprove(t, ctx, server, chain, upstream, sell, wallet, approverPrivate, ownerPolicy, reservations, sellIntent, sellReservation)
	sellReceipt := submit(t, ctx, server, sellApproval, sellIntent, sellReservation)
	sellProof := waitSettlement(t, ctx, server, upstream, runtime, sellReceipt, sellApproval.SignedTransaction, raydiumProgram)
	sellOutput := proofAmount(t, sellProof.OutputAmount)
	if sellProof.InputAmount != buyProof.OutputAmount || sellOutput < proofAmount(t, sell.minimumOutput()) ||
		sellProof.FeeLamports != baseFeeLamports || sellProof.Signature == buyProof.Signature {
		t.Fatalf("unexpected local SELL settlement: %+v", sellProof)
	}
	final := balances(t, ctx, server)
	if final != (walletBalance{sol: 999_990_000, usdc: afterBuy.usdc + sellOutput}) {
		t.Fatalf("SELL proof disagrees with local wallet: %+v", final)
	}
	reconcileReservation(t, ctx, server, reservations, sellIntent, sellReservation)
	path := "/v1/swaps/attempts/" + buyIntent + "/settlement"
	recoveredProof := adapterCall[solana_balance.Settlement](t, ctx, server, http.MethodGet, path, nil, true, http.StatusOK)
	if recoveredProof != buyProof {
		t.Fatal("the subsequent SELL changed the persisted BUY settlement")
	}
	if count, err := upstream.results(); count != 2 || err != nil {
		t.Fatalf("expected one local validator send per attempt, got %d: %v", count, err)
	}
	t.Logf("local Jupiter + Raydium CPMM execution used %s raw USDC, returned %s raw USDC and paid %d fixture lamports", buyProof.InputAmount, sellProof.OutputAmount, initial.sol-final.sol)
}

func localOwnerPolicy(t *testing.T, owner solana.PublicKey) jupiter_signing.OwnerPolicy {
	t.Helper()
	now := time.Now().UTC()
	document := jupiter_signing.OwnerPolicyDocument{SchemaVersion: "1", Owner: owner.String(), ExpiresAt: now.Add(3 * time.Minute)}
	for _, leg := range []swapLeg{buyLeg(1), sellLeg(1)} {
		route, err := leg.policy(owner, document.ExpiresAt)
		if err != nil {
			t.Fatal(err)
		}
		profile, err := jupiter_signing.RouteProfileSHA256(route)
		if err != nil {
			t.Fatal(err)
		}
		document.Routes = append(document.Routes, jupiter_signing.RouteLimits{
			ProfileSHA256: profile, MaximumInputAmount: rawAmount(maxFixtureInput),
			MinimumOutputNumerator: "9", MinimumOutputDenominator: "10",
			MaximumFeeLamports: baseFeeLamports, MaximumSlippageBPS: slippageBPS,
		})
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(private)
	policy, err := jupiter_signing.VerifyOwnerPolicy(raw, ed25519.Sign(private, jupiter_signing.OwnerPolicyMessage(raw)), public, now)
	if err != nil {
		t.Fatal(err)
	}
	return policy
}

func startAdapter(
	t *testing.T, ctx context.Context, dsn string, runtime localRuntime, owner, policyHash string,
	approvalKey ed25519.PublicKey, upstream *httptest.Server,
) (*httptest.Server, *solana_balance.Client, func()) {
	t.Helper()
	market := newJupiterFixtureClient(t, upstream)
	journal := openJournal(t, ctx, dsn)
	chain, err := solana_balance.NewPinnedLoopback(runtime.endpoint, owner, runtime.genesis)
	if err != nil {
		journal.Close()
		t.Fatal(err)
	}
	execution, err := jupiter_execution.New(journal, market, chain, owner, policyHash, approvalKey)
	if err != nil {
		journal.Close()
		t.Fatal(err)
	}
	handler := jupiter_http.Handler(market, chain, owner)
	jupiter_http.RegisterTransactions(handler, chain, execution, executorToken)
	server := httptest.NewServer(handler)
	var once sync.Once
	stop := func() {
		once.Do(func() {
			server.Close()
			journal.Close()
			chain.CloseIdleConnections()
			market.CloseIdleConnections()
		})
	}
	t.Cleanup(stop)
	if status, _ := adapterResponse(t, ctx, server, http.MethodGet, "/healthz", nil, false); status != http.StatusNoContent {
		t.Fatalf("local adapter health returned HTTP %d", status)
	}
	return server, chain, stop
}

func prepareAndApprove(
	t *testing.T, ctx context.Context, server *httptest.Server, chain *solana_balance.Client, upstream *jupiterFixture,
	leg swapLeg, wallet solana.PrivateKey, approver ed25519.PrivateKey, ownerPolicy jupiter_signing.OwnerPolicy,
	reservations *jupiter_signing.PostgresReservations, intent, reservation string,
) jupiter_execution.Request {
	t.Helper()
	owner := wallet.PublicKey()
	quote := adapterCall[quotes.Observation](t, ctx, server, http.MethodPost, "/v1/quotes", leg.quoteRequest(), false, http.StatusOK)
	if quote.Firmness != "indicative" || quote.InAmount != rawAmount(leg.input) || quote.OutAmount != rawAmount(leg.quotedOutput()) ||
		quote.MinOutAmount != leg.minimumOutput() || quote.InputMint != leg.inputMint || quote.OutputMint != leg.outputMint {
		t.Fatalf("unexpected substituted Jupiter quote: %+v", quote)
	}
	prepared := adapterCall[jupiter.PreparedSwap](t, ctx, server, http.MethodPost, "/v1/swaps/prepare", leg.swapRequest(), false, http.StatusOK)
	expires := time.Now().UTC().Truncate(time.Microsecond).Add(20 * time.Second)
	policy, err := leg.policy(owner, expires)
	if err != nil {
		t.Fatal(err)
	}
	if prepared.ProviderRequestID != leg.requestID {
		t.Fatal("substituted Jupiter returned the wrong request ID")
	}
	candidateSHA, err := jupiter_signing.PreparedSHA256(prepared)
	if err != nil {
		t.Fatal(err)
	}
	active := jupiter_signing.Reservation{
		IntentID: intent, ReservationID: reservation, PolicySHA256: ownerPolicy.SHA256(), CandidateSHA256: candidateSHA, Route: policy,
	}
	signer, err := jupiter_signing.New(chain, reservations, testKey(wallet), testKey(approver), ownerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	signingRequest := jupiter_signing.Request{IntentID: intent, ReservationID: reservation, Prepared: prepared}
	if response, err := signer.Sign(ctx, signingRequest); !errors.Is(err, jupiter_signing.ErrReservation) || response != (jupiter_execution.Request{}) {
		t.Fatalf("absent reservation released transaction bytes: %v", err)
	}
	slot := importWallet(t, ctx, server, reservations)
	if err := reservations.ReserveSwap(ctx, active, slot); err != nil {
		t.Fatalf("reserve funds on the account writer: %v", err)
	}
	response, err := signer.Sign(ctx, signingRequest)
	if err != nil {
		t.Fatalf("local Solana signer refused the prepared %s: %v", leg.side, err)
	}
	signed, err := jupiter.ValidateSignedSwap(response.SignedTransaction, owner.String())
	if err != nil {
		t.Fatal(err)
	}
	approvalExpiry := expires
	if prepared.ProviderExpiresAt != nil && prepared.ProviderExpiresAt.Before(approvalExpiry) {
		approvalExpiry = *prepared.ProviderExpiresAt
	}
	if err := reservations.FenceSignedSwap(ctx, active, jupiter_signing.SignedBinding{
		Signature: signed.Signature, SignedTransactionSHA256: signed.SHA256,
		LastValidBlockHeight: prepared.LastValidBlockHeight, ApprovalExpiresAt: approvalExpiry,
	}); err != nil {
		t.Fatal("signer released bytes outside the durable reservation")
	}
	upstream.allow(upstreamExecute{
		SignedTransaction: response.SignedTransaction, RequestID: leg.requestID, LastValidHeight: prepared.LastValidBlockHeight,
	})
	return response
}

func importWallet(t *testing.T, ctx context.Context, server *httptest.Server, reservations *jupiter_signing.PostgresReservations) uint64 {
	t.Helper()
	snapshot := adapterCall[solana_balance.Snapshot](t, ctx, server, http.MethodGet, "/v1/balances?fresh=true", nil, false, http.StatusOK)
	if err := reservations.ImportWalletSnapshot(ctx, snapshot); err != nil {
		t.Fatalf("import the finalized wallet snapshot: %v", err)
	}
	slot := snapshot.Native.Slot
	for _, program := range snapshot.TokenPrograms {
		slot = min(slot, program.Slot)
	}
	return slot
}

func reconcileReservation(
	t *testing.T, ctx context.Context, server *httptest.Server, reservations *jupiter_signing.PostgresReservations,
	intent, reservation string,
) {
	t.Helper()
	importWallet(t, ctx, server, reservations)
	for range 2 {
		if err := reservations.ReconcileSwap(ctx, intent, reservation, loopbackSettlementReader{t, server}); err != nil {
			t.Fatalf("reconcile the finalized reservation: %v", err)
		}
	}
	if _, err := reservations.ActiveSwap(ctx, intent, reservation); !errors.Is(err, jupiter_signing.ErrReservation) {
		t.Fatal("settled reservation remained available for signing")
	}
}

type loopbackSettlementReader struct {
	t      *testing.T
	server *httptest.Server
}

func (reader loopbackSettlementReader) Settlement(ctx context.Context, intent string) (solana_balance.Settlement, error) {
	path := "/v1/swaps/attempts/" + intent + "/settlement"
	return adapterCall[solana_balance.Settlement](reader.t, ctx, reader.server, http.MethodGet, path, nil, true, http.StatusOK), nil
}

type testKey ed25519.PrivateKey

func (key testKey) PublicKey() ed25519.PublicKey {
	return ed25519.PrivateKey(key).Public().(ed25519.PublicKey)
}

func (key testKey) Sign(_ context.Context, message []byte) ([]byte, error) {
	return ed25519.Sign(ed25519.PrivateKey(key), message), nil
}

func submit(t *testing.T, ctx context.Context, server *httptest.Server, request jupiter_execution.Request, intent, reservation string) jupiter_execution.Receipt {
	t.Helper()
	receipt := adapterCall[jupiter_execution.Receipt](t, ctx, server, http.MethodPost, "/v1/swaps/execute", request, true, http.StatusAccepted)
	if receipt.ProviderStatus != "unknown" || receipt.IntentID != intent || receipt.ReservationID != reservation ||
		receipt.Signature == "" || receipt.ClaimedAt.IsZero() {
		t.Fatalf("the lost acknowledgment did not leave a durable unknown attempt: %+v", receipt)
	}
	return receipt
}

func waitSettlement(
	t *testing.T, ctx context.Context, server *httptest.Server, upstream *jupiterFixture, runtime localRuntime,
	receipt jupiter_execution.Receipt, encodedTransaction, raydium string,
) solana_balance.Settlement {
	t.Helper()
	signed, err := jupiter.ValidateSignedSwap(encodedTransaction, receipt.Owner)
	if err != nil || signed.Signature != receipt.Signature {
		t.Fatal("durable attempt differs from the issued approval")
	}
	waitCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	path := "/v1/swaps/attempts/" + receipt.IntentID + "/settlement"
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := upstream.results(); err != nil {
			t.Fatalf("substituted Jupiter failed with genuine local RPC: %v", err)
		}
		status, payload := adapterResponse(t, waitCtx, server, http.MethodGet, path, nil, true)
		if status == http.StatusOK {
			var settlement solana_balance.Settlement
			if err := json.Unmarshal(payload, &settlement); err != nil || settlement.Signature != signed.Signature ||
				settlement.SignedTransactionSHA256 != signed.SHA256 || settlement.ObservedAt.IsZero() ||
				settlement.TransactionSlot == 0 || settlement.ContextSlot < settlement.TransactionSlot {
				t.Fatal("invalid finalized settlement HTTP proof")
			}
			requireRuntimeProgramLogs(t, ctx, runtime, receipt.Signature, raydium)
			return settlement
		}
		var errorBody struct {
			Code string `json:"code"`
		}
		if status != http.StatusConflict || json.Unmarshal(payload, &errorBody) != nil || errorBody.Code != "swap_settlement_pending" {
			t.Fatalf("settlement returned HTTP %d: %s", status, payload)
		}
		select {
		case <-waitCtx.Done():
			t.Fatal("local swap never produced a finalized proof")
		case <-tick.C:
		}
	}
}

func requireRuntimeProgramLogs(t *testing.T, ctx context.Context, runtime localRuntime, signature, raydium string) {
	t.Helper()
	parsed, err := solanaCall[struct {
		Meta struct {
			LogMessages []string `json:"logMessages"`
		} `json:"meta"`
	}](ctx, runtime, "getTransaction", signature, map[string]any{
		"encoding": "json", "commitment": "finalized", "maxSupportedTransactionVersion": 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, program := range []string{jupiterProgram, raydium} {
		if !slices.Contains(parsed.Meta.LogMessages, "Program "+program+" success") {
			t.Fatalf("local transaction omitted successful execution of program %s", program)
		}
	}
}

type walletBalance struct {
	sol, usdc, usdt uint64
}

func balances(t *testing.T, ctx context.Context, server *httptest.Server) walletBalance {
	t.Helper()
	snapshot := adapterCall[solana_balance.Snapshot](t, ctx, server, http.MethodGet, "/v1/balances?fresh=true", nil, false, http.StatusOK)
	wallet := walletBalance{sol: proofAmount(t, snapshot.Native.AmountLamports)}
	seen := make(map[string]bool)
	for _, program := range snapshot.TokenPrograms {
		for _, account := range program.Accounts {
			if program.ProgramID != solana.TokenProgramID.String() || account.Decimals != 6 || seen[account.Mint] {
				t.Fatal("unexpected local wallet token account")
			}
			switch account.Mint {
			case usdcMint:
				wallet.usdc = proofAmount(t, account.AmountRaw)
			case usdtMint:
				wallet.usdt = proofAmount(t, account.AmountRaw)
			default:
				t.Fatal("unexpected local wallet token mint")
			}
			seen[account.Mint] = true
		}
	}
	if !seen[usdcMint] || !seen[usdtMint] {
		t.Fatal("local RPC omitted one of the provisioned wallet accounts")
	}
	return wallet
}

func proofAmount(t *testing.T, raw string) uint64 {
	t.Helper()
	amount, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || raw != rawAmount(amount) {
		t.Fatal("invalid raw amount in local proof")
	}
	return amount
}
