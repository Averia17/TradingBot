package tests

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_reservation_http"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	nvdaSignerChildEnv  = "TRADINGBOT_TEST_JUPITER_SIGNER_CHILD"
	nvdaTestWalletEnv   = "TRADINGBOT_TEST_WALLET_SEED_B64"
	nvdaTestApprovalEnv = "TRADINGBOT_TEST_APPROVAL_SEED_B64"
	nvdaSignerDenied    = 37
)

func TestNVDAxSignerChild(t *testing.T) {
	if os.Getenv(nvdaSignerChildEnv) != "1" {
		t.Skip("subprocess helper for the NVDAx integration")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	runtime := openLocalRuntime(t, ctx)
	chainFactory := func(rpcURL, owner string) (*solana_balance.Client, error) {
		if rpcURL != runtime.endpoint {
			return nil, errors.New("test signer refused a non-runtime RPC endpoint")
		}
		return solana_balance.NewPinnedLoopback(rpcURL, owner, runtime.genesis)
	}
	testMessageKey := func(name string) testKey {
		seed, err := base64.StdEncoding.Strict().DecodeString(os.Getenv(name))
		defer clear(seed)
		if err != nil || len(seed) != ed25519.SeedSize {
			t.Fatal("missing test signer seed")
		}
		return testKey(ed25519.NewKeyFromSeed(seed))
	}
	wallet, approval := testMessageKey(nvdaTestWalletEnv), testMessageKey(nvdaTestApprovalEnv)
	defer clear(wallet)
	defer clear(approval)
	err := jupiter_signer_runtime.Run(ctx, flag.Args(), os.Stdin, os.Stdout, os.Getenv, chainFactory, wallet, approval)
	switch {
	case err == nil:
		os.Exit(0)
	case errors.Is(err, jupiter_signing.ErrReservation):
		os.Exit(nvdaSignerDenied)
	default:
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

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
	reservations, err := jupiter_signing.OpenPinnedPostgresReservations(ctx, dsn, owner.String(), runtime.genesis)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reservations.Close)
	reservationToken := rand.Text() + rand.Text()
	writerHandler, err := jupiter_reservation_http.NewHandler(reservations, reservationToken)
	if err != nil {
		t.Fatal(err)
	}
	writer := httptest.NewServer(writerHandler)
	t.Cleanup(writer.Close)
	policyPath := filepath.Join(t.TempDir(), "owner_policy.json")
	if err := os.WriteFile(policyPath, policy.raw, 0o600); err != nil {
		t.Fatal(err)
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	childEnvironment := []string{
		nvdaSignerChildEnv + "=1",
		"TRADINGBOT_TEST_SOLANA_RPC_URL=" + runtime.endpoint,
		"TRADINGBOT_TEST_SOLANA_GENESIS_HASH=" + runtime.genesis,
		"TRADINGBOT_SOLANA_RPC_URL=" + runtime.endpoint,
		"TRADINGBOT_JUPITER_RESERVATION_URL=" + writer.URL,
		"TRADINGBOT_JUPITER_RESERVATION_TOKEN=" + reservationToken,
		"TRADINGBOT_JUPITER_OWNER_POLICY_PATH=" + policyPath,
		"TRADINGBOT_JUPITER_OWNER_POLICY_SIGNATURE_B64=" + base64.StdEncoding.EncodeToString(policy.signature),
		"TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY=" + base64.StdEncoding.EncodeToString(policy.public),
		nvdaTestWalletEnv + "=" + base64.StdEncoding.EncodeToString(ed25519.PrivateKey(wallet).Seed()),
		nvdaTestApprovalEnv + "=" + base64.StdEncoding.EncodeToString(approver.Seed()),
	}
	runSigner := func(mode string, input []byte) ([]byte, error) {
		// Start only the test binary and limit credentials to this child.
		command := exec.CommandContext(ctx, executable, "-test.run=^TestNVDAxSignerChild$", "--", mode)
		command.Env = childEnvironment
		command.Stdin = bytes.NewReader(input)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		stdout, err := command.Output()
		if err != nil {
			return stdout, fmt.Errorf("signer subprocess: %w: %s", err, stderr.String())
		}
		return stdout, nil
	}
	readyJSON, err := runSigner("--check", nil)
	if err != nil {
		t.Fatal(err)
	}
	var ready struct {
		Owner         string `json:"owner"`
		GenesisHash   string `json:"genesis_hash"`
		PolicySHA256  string `json:"policy_sha256"`
		NativeSlot    uint64 `json:"native_slot"`
		TokenSlot     uint64 `json:"token_slot"`
		Token2022Slot uint64 `json:"token_2022_slot"`
	}
	if json.Unmarshal(readyJSON, &ready) != nil || ready.Owner != owner.String() || ready.GenesisHash != runtime.genesis ||
		ready.PolicySHA256 != policy.SHA256() || min(ready.NativeSlot, ready.TokenSlot, ready.Token2022Slot) == 0 {
		t.Fatal("signer process readiness did not bind the wallet, finalized slots and signed policy")
	}
	start := func() (*httptest.Server, func()) {
		t.Helper()
		server, _, stop := startAdapter(t, ctx, dsn, runtime, owner.String(), policy.SHA256(), public, upstreamHTTP)
		return server, stop
	}
	server, stop := start()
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
		request := jupiter_signing.Request{IntentID: intent, ReservationID: reservation, Prepared: prepared}
		input, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		importWallet(t, ctx, server, reservations)
		rejected, err := runSigner("--sign", input)
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != nvdaSignerDenied || len(rejected) != 0 {
			t.Fatalf("unreserved NVDAx swap released approval: %v", err)
		}
		slot := importWallet(t, ctx, server, reservations)
		if err := reservations.ReserveSwap(ctx, active, slot); err != nil {
			t.Fatalf("reserve NVDAx %s: %v", leg.side, err)
		}
		signed, err := runSigner("--sign", input)
		if err != nil {
			t.Fatalf("verify and sign NVDAx %s: %v", leg.side, err)
		}
		var approval jupiter_execution.Request
		if json.Unmarshal(signed, &approval) != nil || approval.SignedTransaction == "" || approval.Approval == "" || approval.ApprovalSignature == "" {
			t.Fatalf("signer process did not return a signed NVDAx %s approval", leg.side)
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
	server, _ = start()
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

type nvdaOwnerPolicy struct {
	jupiter_signing.OwnerPolicy
	raw, signature []byte
	public         ed25519.PublicKey
}

func nvdaLocalOwnerPolicy(t *testing.T, ctx context.Context, chain *solana_balance.Client, owner solana.PublicKey) (
	nvdaOwnerPolicy, map[string]jupiter_verify.RoutePolicy,
) {
	t.Helper()
	return nvdaLocalOwnerPolicyForFormat(t, ctx, chain, owner, "")
}

func nvdaLocalOwnerPolicyForFormat(t *testing.T, ctx context.Context, chain *solana_balance.Client, owner solana.PublicKey, routeInstructionFormat string) (
	nvdaOwnerPolicy, map[string]jupiter_verify.RoutePolicy,
) {
	t.Helper()
	return nvdaLocalOwnerPolicyForTransport(t, ctx, chain, owner, routeInstructionFormat, "")
}

func nvdaLocalOwnerPolicyForTransport(t *testing.T, ctx context.Context, chain *solana_balance.Client, owner solana.PublicKey, routeInstructionFormat, transport string) (
	nvdaOwnerPolicy, map[string]jupiter_verify.RoutePolicy,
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
		leg.routeInstructionFormat = routeInstructionFormat
		tx, err := leg.candidate(owner, solana.Hash{}, 1)
		computeLimit := uint32(nvdaComputeUnitLimit)
		if transport == jupiter.SolanaRPCTransport {
			tx, err = compileNVDAxBuildFixture(ctx, chain, owner, leg)
			computeLimit = jupiter.BuildComputeUnitLimit
		}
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
			Owner: owner.String(), InputMint: leg.inputMint, OutputMint: leg.outputMint, ExecutionTransport: transport,
			InputDecimals: inputDecimals, OutputDecimals: outputDecimals, MaximumFeeLamports: baseFeeLamports,
			MaximumSlippageBPS: nvdaSlippageBPS, AccountKeys: nvdaKeyStrings(tx.Message.AccountKeys),
			ReadonlyUnsignedAccounts: tx.Message.Header.NumReadonlyUnsignedAccounts,
			InstructionAccounts:      slices.Clone(tx.Message.Instructions[2].Accounts),
			NVDAxCLMM: &jupiter_verify.NVDAxCLMMProfile{
				RouteInstructionFormat: routeInstructionFormat,
				MessageLayoutSHA256:    layout, MintDataSHA256: mint.MintDataSHA256,
				LoadedAddresses: solana_balance.SettlementLoadedAddresses{
					Writable: nvdaKeyStrings(lookup.Writable), Readonly: nvdaKeyStrings(lookup.Readonly),
				},
				ComputeBudgetCaps: jupiter_verify.ComputeBudgetCaps{MaximumUnits: computeLimit},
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
	signature := ed25519.Sign(private, jupiter_signing.OwnerPolicyMessage(raw))
	policy, err := jupiter_signing.VerifyOwnerPolicy(raw, signature, public, now)
	if err != nil {
		t.Fatal(err)
	}
	return nvdaOwnerPolicy{OwnerPolicy: policy, raw: raw, signature: signature, public: public}, routes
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
