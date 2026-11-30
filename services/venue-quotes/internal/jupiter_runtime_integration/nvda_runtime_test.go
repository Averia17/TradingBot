package jupiter_runtime_integration

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestLocalSolanaNVDAxHTTPRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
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
	fundNVDAxWallet(t, ctx, runtime, owner)
	upstream := newNVDAxJupiterFixture(runtime, owner)
	upstreamHTTP := httptest.NewServer(upstream)
	t.Cleanup(upstreamHTTP.Close)
	policyChain, err := solana_balance.NewPinnedLoopback(runtime.endpoint, owner.String(), runtime.genesis)
	if err != nil {
		t.Fatal(err)
	}
	defer policyChain.CloseIdleConnections()
	policy, routes := nvdaLocalOwnerPolicy(t, ctx, policyChain, owner)
	reservations, err := jupiter_signing.OpenPostgresReservations(ctx, dsn, owner.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reservations.Close)
	start := func() (*httptest.Server, *solana_balance.Client, func()) {
		t.Helper()
		return startAdapter(t, ctx, dsn, runtime, owner.String(), policy.SHA256(), public, upstreamHTTP)
	}
	server, chain, stop := start()
	initial := nvdaWalletBalances(t, ctx, server)
	if initial != (nvdaBalance{sol: nvdaInitialSOL, usdc: nvdaInitialUSDC}) {
		t.Fatalf("unexpected initial NVDAx wallet: %+v", initial)
	}

	trade := func(leg nvdaCLMMLeg, intent, reservation string) (jupiter_execution.Request, jupiter_execution.Receipt, uint64) {
		t.Helper()
		quote := adapterCall[quotes.Observation](t, ctx, server, http.MethodPost, "/v1/quotes", leg.quoteRequest(), false, http.StatusOK)
		out := proofAmount(t, quote.OutAmount)
		if out == 0 || quote.InAmount != rawAmount(leg.amount) || quote.InputMint != leg.inputMint ||
			quote.OutputMint != leg.outputMint || quote.MinOutAmount != leg.minimumOutput(out) {
			t.Fatalf("unexpected simulated NVDAx quote: %+v", quote)
		}
		prepared := adapterCall[jupiter.PreparedSwap](t, ctx, server, http.MethodPost, "/v1/swaps/prepare",
			leg.swapRequest(quote.MinOutAmount), false, http.StatusOK)
		if prepared.ProviderRequestID != leg.requestID {
			t.Fatal("Jupiter fixture changed the request ID")
		}
		candidateSHA, err := jupiter_signing.PreparedSHA256(prepared)
		if err != nil {
			t.Fatal(err)
		}
		route := routes[leg.side]
		route.InputAmount = rawAmount(leg.amount)
		route.MinimumOutputAmount = quote.MinOutAmount
		route.ExpiresAt = time.Now().UTC().Truncate(time.Microsecond).Add(25 * time.Second)
		active := jupiter_signing.Reservation{
			IntentID: intent, ReservationID: reservation, PolicySHA256: policy.SHA256(), CandidateSHA256: candidateSHA, Route: route,
		}
		signer, err := jupiter_signing.New(chain, reservations, testKey(wallet), testKey(approver), policy)
		if err != nil {
			t.Fatal(err)
		}
		request := jupiter_signing.Request{IntentID: intent, ReservationID: reservation, Prepared: prepared}
		if result, err := signer.Sign(ctx, request); !errors.Is(err, jupiter_signing.ErrReservation) || result != (jupiter_execution.Request{}) {
			t.Fatalf("unreserved NVDAx swap released approval: %v", err)
		}
		slot := importWallet(t, ctx, server, reservations)
		if err := reservations.ReserveSwap(ctx, active, slot); err != nil {
			t.Fatalf("reserve NVDAx %s: %v", leg.side, err)
		}
		approval, err := signer.Sign(ctx, request)
		if err != nil {
			t.Fatalf("verify and sign NVDAx %s: %v", leg.side, err)
		}
		upstream.allow(upstreamExecute{
			SignedTransaction: approval.SignedTransaction, RequestID: prepared.ProviderRequestID, LastValidHeight: prepared.LastValidBlockHeight,
		})
		return approval, submit(t, ctx, server, approval, intent, reservation), out
	}
	settle := func(leg nvdaCLMMLeg, approval jupiter_execution.Request, receipt jupiter_execution.Receipt, preview uint64) solana_balance.Settlement {
		t.Helper()
		proof := waitSettlement(t, ctx, server, upstream.jupiterFixture, runtime, receipt, approval.SignedTransaction, nvdaCLMMProgram)
		if proof.InputAmount != rawAmount(leg.amount) || proof.OutputAmount != rawAmount(preview) || proof.FeeLamports != baseFeeLamports {
			t.Fatalf("unexpected finalized NVDAx %s: %+v", leg.side, proof)
		}
		reconcileReservation(t, ctx, server, reservations, receipt.IntentID, receipt.ReservationID)
		return proof
	}

	buy := nvdaBuyLeg(1_000_000)
	approval, receipt, preview := trade(buy, buyIntent, buyReservation)
	stop()
	server, chain, _ = start()
	if replay := submit(t, ctx, server, approval, buyIntent, buyReservation); replay.Signature != receipt.Signature ||
		!replay.ClaimedAt.Equal(receipt.ClaimedAt) {
		t.Fatal("restart did not replay the durable NVDAx BUY attempt")
	}
	buyProof := settle(buy, approval, receipt, preview)
	buyOutput := proofAmount(t, buyProof.OutputAmount)
	afterBuy := nvdaWalletBalances(t, ctx, server)
	if afterBuy != (nvdaBalance{sol: initial.sol - 5_000, usdc: initial.usdc - buy.amount, nvdax: buyOutput}) {
		t.Fatalf("NVDAx BUY proof disagrees with balances: %+v", afterBuy)
	}

	sell := nvdaSellLeg(buyOutput)
	approval, receipt, preview = trade(sell, sellIntent, sellReservation)
	sellProof := settle(sell, approval, receipt, preview)
	sellOutput := proofAmount(t, sellProof.OutputAmount)
	final := nvdaWalletBalances(t, ctx, server)
	if final != (nvdaBalance{sol: initial.sol - 10_000, usdc: afterBuy.usdc + sellOutput}) {
		t.Fatalf("NVDAx SELL proof disagrees with balances: %+v", final)
	}
	path := "/v1/swaps/attempts/" + buyIntent + "/settlement"
	if recovered := adapterCall[solana_balance.Settlement](t, ctx, server, http.MethodGet, path, nil, true, http.StatusOK); recovered != buyProof {
		t.Fatal("NVDAx SELL changed the persisted BUY settlement")
	}
	if count, err := upstream.results(); count != 2 || err != nil {
		t.Fatalf("expected one local send per NVDAx attempt, got %d: %v", count, err)
	}
	t.Logf("NVDAx BUY slot %d %s: %s raw USDC -> %s raw NVDAx", buyProof.TransactionSlot, buyProof.Signature, buyProof.InputAmount, buyProof.OutputAmount)
	t.Logf("NVDAx SELL slot %d %s: %s raw NVDAx -> %s raw USDC", sellProof.TransactionSlot, sellProof.Signature, sellProof.InputAmount, sellProof.OutputAmount)
	t.Logf("verified round-trip cost: %d raw USDC and %d local lamports", initial.usdc-final.usdc, initial.sol-final.sol)
}

func nvdaLocalOwnerPolicy(t *testing.T, ctx context.Context, chain *solana_balance.Client, owner solana.PublicKey) (
	jupiter_signing.OwnerPolicy, map[string]jupiter_verify.RoutePolicy,
) {
	t.Helper()
	now := time.Now().UTC()
	document := jupiter_signing.OwnerPolicyDocument{SchemaVersion: "1", Owner: owner.String(), ExpiresAt: now.Add(3 * time.Minute)}
	mint, err := chain.XStockTransferPolicy(ctx, nvdaMint)
	if err != nil {
		t.Fatal(err)
	}
	routes := make(map[string]jupiter_verify.RoutePolicy, 2)
	for _, leg := range []nvdaCLMMLeg{nvdaBuyLeg(1), nvdaSellLeg(1)} {
		// Owner profiles are compiled from the test's route templates and
		// finalized on-chain state before reading any Jupiter response.
		tx, err := leg.candidate(owner, solana.Hash{}, 1)
		if err != nil {
			t.Fatal(err)
		}
		layout, err := jupiter_verify.NVDAxMessageLayoutSHA256(tx.Message)
		if err != nil {
			t.Fatal(err)
		}
		lookup, err := chain.ResolveLookupTables(ctx, tx.Message)
		if err != nil {
			t.Fatal(err)
		}
		inputDecimals, outputDecimals, minimumDenominator := uint8(6), uint8(8), "2"
		if leg.side == "SELL" {
			inputDecimals, outputDecimals, minimumDenominator = 8, 6, "1"
		}
		route := jupiter_verify.RoutePolicy{
			Owner: owner.String(), InputMint: leg.inputMint, OutputMint: leg.outputMint,
			InputDecimals: inputDecimals, OutputDecimals: outputDecimals, MaximumFeeLamports: baseFeeLamports,
			MaximumSlippageBPS: nvdaSlippageBPS, AccountKeys: nvdaKeyStrings(tx.Message.AccountKeys),
			ReadonlyUnsignedAccounts: tx.Message.Header.NumReadonlyUnsignedAccounts,
			InstructionAccounts:      slices.Clone(tx.Message.Instructions[2].Accounts),
			NVDAxCLMM: &jupiter_verify.NVDAxCLMMProfile{
				MessageLayoutSHA256: layout, MintDataSHA256: mint.MintDataSHA256,
				LoadedAddresses: solana_balance.SettlementLoadedAddresses{
					Writable: nvdaKeyStrings(lookup.Writable), Readonly: nvdaKeyStrings(lookup.Readonly),
				},
				ComputeBudgetCaps: jupiter_verify.ComputeBudgetCaps{MaximumUnits: nvdaComputeUnitLimit},
			},
		}
		profile, err := jupiter_signing.RouteProfileSHA256(route)
		if err != nil {
			t.Fatal(err)
		}
		routes[leg.side] = route
		document.Routes = append(document.Routes, jupiter_signing.RouteLimits{
			ProfileSHA256: profile, MaximumInputAmount: "10000000",
			MinimumOutputNumerator: "1", MinimumOutputDenominator: minimumDenominator,
			MaximumFeeLamports: baseFeeLamports, MaximumSlippageBPS: nvdaSlippageBPS,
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
	return policy, routes
}

func nvdaKeyStrings(keys solana.PublicKeySlice) []string {
	out := make([]string, len(keys))
	for i, key := range keys {
		out[i] = key.String()
	}
	return out
}

type nvdaBalance struct {
	sol, usdc, nvdax uint64
}

func nvdaWalletBalances(t *testing.T, ctx context.Context, server *httptest.Server) nvdaBalance {
	t.Helper()
	snapshot := adapterCall[solana_balance.Snapshot](t, ctx, server, http.MethodGet, "/v1/balances?fresh=true", nil, false, http.StatusOK)
	balance := nvdaBalance{sol: proofAmount(t, snapshot.Native.AmountLamports)}
	seen := make(map[string]bool, 2)
	for _, program := range snapshot.TokenPrograms {
		for _, account := range program.Accounts {
			switch {
			case account.Mint == usdcMint && account.Decimals == 6 && program.ProgramID == solana.TokenProgramID.String():
				balance.usdc = proofAmount(t, account.AmountRaw)
			case account.Mint == nvdaMint && account.Decimals == 8 && program.ProgramID == solana.Token2022ProgramID.String():
				balance.nvdax = proofAmount(t, account.AmountRaw)
			default:
				t.Fatal("unexpected mint or token program in NVDAx wallet")
			}
			if seen[account.Mint] {
				t.Fatal("duplicate account for a mint in NVDAx wallet")
			}
			seen[account.Mint] = true
		}
	}
	if len(seen) != 2 {
		t.Fatal("local RPC omitted one of the provisioned NVDAx wallet accounts")
	}
	return balance
}
