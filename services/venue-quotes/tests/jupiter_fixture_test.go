package tests

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"sync"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
)

const (
	maxFixtureInput = 10_000_000
	slippageBPS     = 10
	baseFeeLamports = "5000"
)

type swapLeg struct {
	side, requestID         string
	inputMint, outputMint   string
	inputVault, outputVault string
	input                   uint64
}

func buyLeg(amount uint64) swapLeg {
	return swapLeg{"BUY", "localnet-usdc-buy", usdcMint, usdtMint, usdcVault, usdtVault, amount}
}

func sellLeg(amount uint64) swapLeg {
	return swapLeg{"SELL", "localnet-usdt-sell", usdtMint, usdcMint, usdtVault, usdcVault, amount}
}

func (leg swapLeg) quotedOutput() uint64 {
	// Use a conservative quote for the fixture's pool spread and fees.
	return leg.input * 95 / 100
}

func (leg swapLeg) minimumOutput() string {
	return rawAmount(leg.quotedOutput() * (10_000 - slippageBPS) / 10_000)
}

func (leg swapLeg) swapRequest() jupiter.SwapRequest {
	return jupiter.SwapRequest{
		Side: leg.side, AssetMint: usdtMint, InAmount: rawAmount(leg.input), MinOutAmount: leg.minimumOutput(), SlippageBPS: slippageBPS,
	}
}

func (leg swapLeg) quoteRequest() quotes.Request {
	return quotes.Request{Network: quotes.SolanaMainnet, InputMint: leg.inputMint, OutputMint: leg.outputMint, InAmount: rawAmount(leg.input)}
}

var instructionAccounts = []uint16{7, 0, 1, 2, 10, 8, 10, 9, 10, 11, 0, 12, 13, 3, 1, 2, 4, 5, 7, 7, 14, 8, 6}

func (leg swapLeg) routeKeys(owner solana.PublicKey) (solana.PublicKeySlice, error) {
	input, output := key(leg.inputMint), key(leg.outputMint)
	source, _, err := solana.FindAssociatedTokenAddress(owner, input)
	if err != nil {
		return nil, err
	}
	destination, _, err := solana.FindAssociatedTokenAddress(owner, output)
	if err != nil {
		return nil, err
	}
	return solana.PublicKeySlice{
		owner, source, destination, key(raydiumPool), key(leg.inputVault), key(leg.outputVault), key(raydiumObs),
		solana.TokenProgramID, output, key(jupiterEvent), key(jupiterProgram), key(raydiumProgram),
		key(raydiumAuth), key(raydiumConfig), input,
	}, nil
}

func (leg swapLeg) policy(owner solana.PublicKey, expires time.Time) (jupiter_verify.RoutePolicy, error) {
	keys, err := leg.routeKeys(owner)
	if err != nil {
		return jupiter_verify.RoutePolicy{}, err
	}
	pinned := make([]string, len(keys))
	for i, k := range keys {
		pinned[i] = k.String()
	}
	return jupiter_verify.RoutePolicy{
		Owner: owner.String(), InputMint: leg.inputMint, OutputMint: leg.outputMint, InputDecimals: 6, OutputDecimals: 6,
		InputAmount: rawAmount(leg.input), MinimumOutputAmount: leg.minimumOutput(),
		MaximumFeeLamports: baseFeeLamports, MaximumSlippageBPS: slippageBPS,
		AccountKeys: pinned, ReadonlyUnsignedAccounts: 8, InstructionAccounts: instructionAccounts, ExpiresAt: expires,
	}, nil
}

// candidate uses the pinned official Jupiter v6 route layout. The local
// validator, rather than the substituted API, executes the encoded route.
func (leg swapLeg) candidate(owner solana.PublicKey, blockhash solana.Hash) (string, error) {
	keys, err := leg.routeKeys(owner)
	if err != nil {
		return "", err
	}
	data := []byte{229, 23, 203, 151, 122, 227, 173, 42, 1, 0, 0, 0, 46, 100, 0, 1}
	data = binary.LittleEndian.AppendUint64(data, leg.input)
	data = binary.LittleEndian.AppendUint64(data, leg.quotedOutput())
	data = binary.LittleEndian.AppendUint16(data, slippageBPS)
	data = append(data, 0)
	tx := &solana.Transaction{
		Signatures: []solana.Signature{{}},
		Message: solana.Message{
			Header:          solana.MessageHeader{NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: 8},
			RecentBlockhash: blockhash, AccountKeys: keys,
			Instructions: []solana.CompiledInstruction{{ProgramIDIndex: 10, Accounts: instructionAccounts, Data: data}},
		},
	}
	tx.Message.SetVersion(solana.MessageVersionV0)
	if err := tx.Sanitize(); err != nil {
		return "", err
	}
	return tx.ToBase64()
}

type upstreamExecute struct {
	SignedTransaction string `json:"signedTransaction"`
	RequestID         string `json:"requestId"`
	LastValidHeight   string `json:"lastValidBlockHeight"`
}

type jupiterFixture struct {
	runtime localRuntime
	owner   solana.PublicKey

	mu       sync.Mutex
	approved map[string]upstreamExecute
	sends    int
	failures []error
}

func (fixture *jupiterFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("x-api-key") != fixtureAPIKey {
		fixture.fail(w, errors.New("missing fixture Jupiter key"))
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/swap/v2/order":
		fixture.order(w, r)
	case r.Method == http.MethodPost && r.URL.Path == "/swap/v2/execute" && r.URL.RawQuery == "":
		fixture.execute(w, r)
	default:
		fixture.fail(w, errors.New("unexpected fixture Jupiter request"))
	}
}

func (fixture *jupiterFixture) order(w http.ResponseWriter, r *http.Request) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	amount, valid := quotes.PositiveAmount(query.Get("amount"))
	if err != nil || !valid || amount > maxFixtureInput {
		fixture.fail(w, errors.New("invalid fixture Jupiter amount"))
		return
	}
	leg := buyLeg(amount)
	if query.Get("inputMint") == usdtMint {
		leg = sellLeg(amount)
	}
	expected := url.Values{"inputMint": {leg.inputMint}, "outputMint": {leg.outputMint}, "amount": {rawAmount(amount)}}
	if query.Has("taker") {
		expected.Set("taker", fixture.owner.String())
		expected.Set("swapMode", "ExactIn")
		expected.Set("slippageBps", rawAmount(slippageBPS))
		expected.Set("excludeRouters", "jupiterz,dflow,okx")
		expected.Set("maxSupportedTransactionVersion", "0")
	}
	if !reflect.DeepEqual(query, expected) {
		fixture.fail(w, errors.New("invalid fixture Jupiter order parameters"))
		return
	}
	result := map[string]any{
		"inputMint": leg.inputMint, "outputMint": leg.outputMint, "inAmount": rawAmount(amount),
		"outAmount": rawAmount(leg.quotedOutput()), "otherAmountThreshold": leg.minimumOutput(),
		"swapMode": "ExactIn", "router": "metis", "requestId": leg.requestID, "transaction": nil, "taker": nil,
		"routePlan": []map[string]any{{"swapInfo": map[string]string{"label": "Raydium CPMM"}}},
	}
	if query.Has("taker") {
		block, err := fixture.latestBlockhash(r.Context())
		if err != nil {
			fixture.fail(w, err)
			return
		}
		candidate, err := leg.candidate(fixture.owner, block.Blockhash)
		if err != nil {
			fixture.fail(w, err)
			return
		}
		result["transaction"], result["taker"] = candidate, fixture.owner.String()
		result["slippageBps"], result["transactionVersion"] = slippageBPS, 0
		result["lastValidBlockHeight"], result["gasless"] = rawAmount(block.LastValidHeight), false
		result["signatureFeePayer"], result["signatureFeeLamports"] = fixture.owner.String(), 5_000
		result["prioritizationFeeLamports"], result["rentFeeLamports"] = 0, 0
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

type latestBlock struct {
	Blockhash       solana.Hash `json:"blockhash"`
	LastValidHeight uint64      `json:"lastValidBlockHeight"`
}

func (fixture *jupiterFixture) latestBlockhash(ctx context.Context) (latestBlock, error) {
	result, err := solanaCall[struct {
		Value latestBlock `json:"value"`
	}](ctx, fixture.runtime, "getLatestBlockhash", map[string]string{"commitment": "confirmed"})
	if err != nil {
		return latestBlock{}, err
	}
	if result.Value.Blockhash == (solana.Hash{}) || result.Value.LastValidHeight == 0 {
		return latestBlock{}, errors.New("local Solana RPC did not provide a usable blockhash")
	}
	return result.Value, nil
}

func (fixture *jupiterFixture) execute(w http.ResponseWriter, r *http.Request) {
	var request upstreamExecute
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		fixture.fail(w, errors.New("could not parse substituted Jupiter execution"))
		return
	}
	fixture.mu.Lock()
	expected, ok := fixture.approved[request.RequestID]
	if ok && request == expected {
		delete(fixture.approved, request.RequestID)
		fixture.sends++
	}
	fixture.mu.Unlock()
	if !ok || request != expected {
		fixture.fail(w, errors.New("substituted Jupiter refused unsigned, changed, or duplicate bytes"))
		return
	}
	signed, err := jupiter.ValidateSignedSwap(request.SignedTransaction, fixture.owner.String())
	if err != nil {
		fixture.fail(w, err)
		return
	}
	sig, err := solanaCall[string](r.Context(), fixture.runtime, "sendTransaction", request.SignedTransaction, map[string]any{
		"encoding": "base64", "skipPreflight": false, "preflightCommitment": "confirmed", "maxRetries": 0,
	})
	if err != nil || sig != signed.Signature {
		fixture.fail(w, fmt.Errorf("local validator did not accept the exact approved swap: %v", err))
		return
	}
	// Deliberately lose the provider acknowledgment. PostgreSQL must retain
	// the original signed attempt while settlement comes from the validator.
	http.Error(w, "substituted upstream response lost", http.StatusGatewayTimeout)
}

func (fixture *jupiterFixture) allow(request upstreamExecute) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	fixture.approved[request.RequestID] = request
}

func (fixture *jupiterFixture) fail(w http.ResponseWriter, err error) {
	fixture.mu.Lock()
	fixture.failures = append(fixture.failures, err)
	fixture.mu.Unlock()
	http.Error(w, "substituted upstream request failed", http.StatusServiceUnavailable)
}

func (fixture *jupiterFixture) results() (int, error) {
	fixture.mu.Lock()
	defer fixture.mu.Unlock()
	return fixture.sends, errors.Join(fixture.failures...)
}

func rawAmount(amount uint64) string { return strconv.FormatUint(amount, 10) }
