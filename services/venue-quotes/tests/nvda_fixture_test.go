package tests

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	nvdaMint             = solana_balance.XStockNVDAMint
	nvdaPool             = "49iMatQtoyabsYAQc8GafVq6aeBFVDxSRH44oiatyyw6"
	nvdaCLMMProgram      = "CAMMCzo5YL8w4VFF8KVHrK22GGUsp5VTaW7grrKgrWqK"
	nvdaConfig           = "DrdecJVzkaRsf1TQu1g7iFncaokikVTHqpzPjenjRySY"
	nvdaObservation      = "BhVGr6ZSa3kDc2d1XHXHTfoGQos8RbeDTjJfBaXMoLQH"
	nvdaBitmap           = "4iGbEJNTpdZAUAF8N23w4zXBe1wsq3V3sjRXzMv5EkF6"
	nvdaUSDCVault        = "4JEtq7NraU9U5URcCKSv6sWRRgDSuSnUjYDqpSJSWohY"
	nvdaTokenVault       = "DyKsypuzQvhi37K8UvjCMBC43h4HtW4r6jhWoqHyrSSe"
	nvdaALT              = "GQqGAHmgcyP6UE5LPJZi1C3vfPKr8izRsH5YUPMSfWi7"
	nvdaSlippageBPS      = 50
	nvdaComputeUnitLimit = 100_000
	nvdaInitialUSDC      = 10_000_000
	nvdaInitialSOL       = 1_000_000_000
)

var nvdaBuyTicks = [3]string{
	"EuBchY91eh6kfQnN7f37EmAcjnufUJ3sduTmDGzYJJdq",
	"3Cyzapi5APrMb694piGvTiah5Kfn3ADcbf1p4jM7KN9j",
	"6qAmaQgdv99N3VfDRCEUNASwgMiRv7mXANfjsJzgM7Gh",
}

var nvdaSellTicks = [3]string{
	"EuBchY91eh6kfQnN7f37EmAcjnufUJ3sduTmDGzYJJdq",
	"A6h31Uaw1zdSuC2znYWxk7tTkBWUPQpxPaij9PXd1Rmb",
	"DytSCKLA96WB6gjHSWJceXHnu2yDMPzTjcuiGzzmSY5Z",
}

type nvdaCLMMLeg struct {
	side, requestID        string
	inputMint, outputMint  string
	amount                 uint64
	ticks                  [3]string
	routeInstructionFormat string
}

func nvdaBuyLeg(amount uint64) nvdaCLMMLeg {
	return nvdaCLMMLeg{side: "BUY", requestID: "localnet-nvdax-buy", inputMint: usdcMint, outputMint: nvdaMint, amount: amount, ticks: nvdaBuyTicks}
}

func nvdaSellLeg(amount uint64) nvdaCLMMLeg {
	return nvdaCLMMLeg{side: "SELL", requestID: "localnet-nvdax-sell", inputMint: nvdaMint, outputMint: usdcMint, amount: amount, ticks: nvdaSellTicks}
}

func (leg nvdaCLMMLeg) quoteRequest() quotes.Request {
	return quotes.Request{
		Network: quotes.SolanaMainnet, InputMint: leg.inputMint, OutputMint: leg.outputMint, InAmount: rawAmount(leg.amount),
	}
}

func (leg nvdaCLMMLeg) swapRequest(minOutput string) jupiter.SwapRequest {
	return jupiter.SwapRequest{
		Side: leg.side, AssetMint: nvdaMint, InAmount: rawAmount(leg.amount), MinOutAmount: minOutput, SlippageBPS: nvdaSlippageBPS,
	}
}

func (leg nvdaCLMMLeg) minimumOutput(quoted uint64) string {
	const basisPoints, scale = 10_000, 10_000 - nvdaSlippageBPS
	return rawAmount((quoted/basisPoints)*scale + (quoted%basisPoints)*scale/basisPoints)
}

func nvdaProgramForMint(mint string) solana.PublicKey {
	if mint == nvdaMint {
		return solana.Token2022ProgramID
	}
	return solana.TokenProgramID
}

func (leg nvdaCLMMLeg) userATAs(owner solana.PublicKey) (input, output solana.PublicKey, err error) {
	input, _, err = solana.FindAssociatedTokenAddressWithProgram(owner, key(leg.inputMint), nvdaProgramForMint(leg.inputMint))
	if err != nil {
		return input, output, err
	}
	output, _, err = solana.FindAssociatedTokenAddressWithProgram(owner, key(leg.outputMint), nvdaProgramForMint(leg.outputMint))
	return input, output, err
}

// candidate uses the same v0 lookup table and Raydium CPI for both formats.
// Reversing the swap changes the directional roles and the ordered tick arrays.
// Route leg enum 40 is RaydiumClmmV2. Its SwapV2 CPI accepts both token programs.
func (leg nvdaCLMMLeg) candidate(owner solana.PublicKey, blockhash solana.Hash, quotedOutput uint64) (*solana.Transaction, error) {
	input, output, err := leg.userATAs(owner)
	if err != nil {
		return nil, err
	}
	var ticks [3]solana.PublicKey
	for i, tick := range leg.ticks {
		ticks[i], err = solana.PublicKeyFromBase58(tick)
		if err != nil || ticks[i].IsZero() {
			return nil, errors.New("missing NVDAx CLMM tick array")
		}
	}
	inputVault, outputVault, inputMint, outputMint := uint16(10), uint16(13), uint16(20), uint16(17)
	inputProgram, outputProgram := uint16(15), uint16(16)
	if leg.side == "SELL" {
		inputVault, outputVault, inputMint, outputMint = outputVault, inputVault, outputMint, inputMint
		inputProgram, outputProgram = outputProgram, inputProgram
	}
	var data []byte
	var accounts []uint16
	switch leg.routeInstructionFormat {
	case "":
		data = []byte{229, 23, 203, 151, 122, 227, 173, 42, 1, 0, 0, 0, 40, 100, 0, 1}
		data = binary.LittleEndian.AppendUint64(data, leg.amount)
		data = binary.LittleEndian.AppendUint64(data, quotedOutput)
		data = binary.LittleEndian.AppendUint16(data, nvdaSlippageBPS)
		data = append(data, 0)
		accounts = []uint16{16, 0, 4, 3, 7, outputMint, 7, 8, 7}
	case jupiter_verify.NVDAxRouteV2Format:
		data = []byte{187, 100, 250, 204, 49, 196, 175, 20}
		data = binary.LittleEndian.AppendUint64(data, leg.amount)
		data = binary.LittleEndian.AppendUint64(data, quotedOutput)
		data = binary.LittleEndian.AppendUint16(data, nvdaSlippageBPS)
		data = binary.LittleEndian.AppendUint16(data, 0) // platform fee
		data = binary.LittleEndian.AppendUint16(data, 0) // positive slippage
		data = binary.LittleEndian.AppendUint32(data, 1) // one route step
		data = append(data, 40)                          // RaydiumClmmV2
		data = binary.LittleEndian.AppendUint16(data, 10_000)
		data = append(data, 0, 1) // input and output slots
		accounts = []uint16{0, 4, 3, inputMint, outputMint, inputProgram, outputProgram, 7, 8, 7}
	default:
		return nil, errors.New("unknown NVDAx fixture route format")
	}
	accounts = append(accounts,
		18, 0, 19, 9, 4, 3, inputVault, outputVault, 12, 15, 16, 14, inputMint, outputMint,
		11, 5, 1, 2, 7, // CLMM bitmap, ordered tick arrays, and trailing JUP6
	)
	tx := &solana.Transaction{
		Signatures: []solana.Signature{{}},
		Message: solana.Message{
			Header:          solana.MessageHeader{NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: 3},
			RecentBlockhash: blockhash,
			AccountKeys: solana.PublicKeySlice{
				owner, ticks[1], ticks[2], output, input, ticks[0], solana.ComputeBudget, key(jupiterProgram), key(jupiterEvent),
			},
			Instructions: []solana.CompiledInstruction{
				{ProgramIDIndex: 6, Data: binary.LittleEndian.AppendUint32([]byte{2}, nvdaComputeUnitLimit)},
				{ProgramIDIndex: 6, Data: binary.LittleEndian.AppendUint64([]byte{3}, 0)},
				{ProgramIDIndex: 7, Data: data, Accounts: accounts},
			},
			AddressTableLookups: solana.MessageAddressTableLookupSlice{
				{AccountKey: key(nvdaALT), WritableIndexes: []uint8{179, 185, 182, 184, 188}, ReadonlyIndexes: []uint8{15, 0, 156, 192, 187, 190, 19}},
			},
		},
	}
	tx.Message.SetVersion(solana.MessageVersionV0)
	if err := tx.Sanitize(); err != nil {
		return nil, err
	}
	return tx, nil
}

type nvdaXJupiterFixture struct {
	*jupiterFixture
	routeInstructionFormat string
}

func newNVDAxJupiterFixture(runtime localRuntime, owner solana.PublicKey) *nvdaXJupiterFixture {
	return &nvdaXJupiterFixture{
		jupiterFixture: &jupiterFixture{runtime: runtime, owner: owner, approved: make(map[string]upstreamExecute)},
	}
}

func (fixture *nvdaXJupiterFixture) leg(side string, amount uint64) nvdaCLMMLeg {
	leg := nvdaBuyLeg(amount)
	if side == "SELL" {
		leg = nvdaSellLeg(amount)
	}
	leg.routeInstructionFormat = fixture.routeInstructionFormat
	return leg
}

func (fixture *nvdaXJupiterFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/swap/v2/order" {
		fixture.jupiterFixture.ServeHTTP(w, r)
		return
	}
	if r.Header.Get("x-api-key") != fixtureAPIKey {
		fixture.fail(w, errors.New("missing fixture Jupiter key"))
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	amount, valid := quotes.PositiveAmount(query.Get("amount"))
	if err != nil || !valid || amount > 10_000_000 {
		fixture.fail(w, errors.New("invalid NVDAx fixture amount"))
		return
	}
	leg := fixture.leg("BUY", amount)
	if query.Get("inputMint") == nvdaMint {
		leg = fixture.leg("SELL", amount)
	}
	expected := url.Values{"inputMint": {leg.inputMint}, "outputMint": {leg.outputMint}, "amount": {rawAmount(amount)}}
	if query.Has("taker") {
		expected.Set("taker", fixture.owner.String())
		expected.Set("swapMode", "ExactIn")
		expected.Set("slippageBps", rawAmount(nvdaSlippageBPS))
		expected.Set("excludeRouters", "jupiterz,dflow,okx")
		expected.Set("maxSupportedTransactionVersion", "0")
	}
	if !reflect.DeepEqual(query, expected) {
		fixture.fail(w, errors.New("invalid NVDAx fixture Jupiter order parameters"))
		return
	}
	block, err := fixture.latestBlockhash(r.Context())
	if err != nil {
		fixture.fail(w, err)
		return
	}
	out, err := fixture.preview(r.Context(), leg, block.Blockhash)
	if err != nil {
		fixture.fail(w, err)
		return
	}
	result := map[string]any{
		"inputMint": leg.inputMint, "outputMint": leg.outputMint, "inAmount": rawAmount(amount),
		"outAmount": rawAmount(out), "otherAmountThreshold": leg.minimumOutput(out),
		"swapMode": "ExactIn", "router": "metis", "requestId": leg.requestID, "transaction": nil, "taker": nil,
		"routePlan": []map[string]any{{"swapInfo": map[string]string{"label": "Raydium CLMM"}}},
	}
	if query.Has("taker") {
		candidate, err := leg.candidate(fixture.owner, block.Blockhash, out)
		if err != nil {
			fixture.fail(w, err)
			return
		}
		encoded, err := candidate.ToBase64()
		if err != nil {
			fixture.fail(w, err)
			return
		}
		message, err := candidate.Message.MarshalBinary()
		if err != nil {
			fixture.fail(w, err)
			return
		}
		fee, err := solanaCall[struct {
			Value *uint64 `json:"value"`
		}](r.Context(), fixture.runtime, "getFeeForMessage", base64.StdEncoding.EncodeToString(message), map[string]string{"commitment": "confirmed"})
		if err != nil || fee.Value == nil || *fee.Value != 5_000 {
			fixture.fail(w, fmt.Errorf("local zero-priority NVDAx message did not have the expected base fee: %v", err))
			return
		}
		result["transaction"], result["taker"] = encoded, fixture.owner.String()
		result["slippageBps"], result["transactionVersion"] = nvdaSlippageBPS, 0
		result["lastValidBlockHeight"], result["gasless"] = rawAmount(block.LastValidHeight), false
		result["signatureFeePayer"], result["signatureFeeLamports"] = fixture.owner.String(), *fee.Value
		result["prioritizationFeeLamports"], result["rentFeeLamports"] = 0, 0
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}

type nvdaFixtureTokenAccount struct {
	Owner string   `json:"owner"`
	Data  []string `json:"data"`
}

func (fixture *nvdaXJupiterFixture) preview(ctx context.Context, leg nvdaCLMMLeg, blockhash solana.Hash) (uint64, error) {
	input, output, err := leg.userATAs(fixture.owner)
	if err != nil {
		return 0, err
	}
	addresses := []string{input.String(), output.String()}
	before, err := solanaCall[struct {
		Value []*nvdaFixtureTokenAccount `json:"value"`
	}](ctx, fixture.runtime, "getMultipleAccounts", addresses, map[string]string{"encoding": "base64", "commitment": "confirmed"})
	if err != nil {
		return 0, err
	}
	inputBefore, outputBefore, err := nvdaFixtureAmounts(before.Value, fixture.owner, leg)
	if err != nil {
		return 0, err
	}
	// A minimal positive quote is used only for the unsigned read-only
	// preview. The measured amount is used in the prepared transaction.
	candidate, err := leg.candidate(fixture.owner, blockhash, 1)
	if err != nil {
		return 0, err
	}
	encoded, err := candidate.ToBase64()
	if err != nil {
		return 0, err
	}
	result, err := solanaCall[struct {
		Value struct {
			Err      json.RawMessage            `json:"err"`
			Logs     []string                   `json:"logs"`
			Accounts []*nvdaFixtureTokenAccount `json:"accounts"`
		} `json:"value"`
	}](ctx, fixture.runtime, "simulateTransaction", encoded, map[string]any{
		"encoding": "base64", "commitment": "confirmed", "sigVerify": false,
		"accounts": map[string]any{"encoding": "base64", "addresses": addresses},
	})
	if err != nil {
		return 0, err
	}
	if string(result.Value.Err) != "null" ||
		!slices.Contains(result.Value.Logs, "Program "+nvdaCLMMProgram+" success") ||
		!slices.Contains(result.Value.Logs, "Program "+jupiterProgram+" success") {
		return 0, fmt.Errorf("local %s CLMM simulation failed: %s (%v)", leg.side, result.Value.Err, result.Value.Logs)
	}
	inputAfter, outputAfter, err := nvdaFixtureAmounts(result.Value.Accounts, fixture.owner, leg)
	if err != nil {
		return 0, err
	}
	if inputBefore < inputAfter || inputBefore-inputAfter != leg.amount || outputAfter <= outputBefore {
		return 0, errors.New("local preview did not execute the exact NVDAx input and positive output")
	}
	return outputAfter - outputBefore, nil
}

func nvdaFixtureAmounts(accounts []*nvdaFixtureTokenAccount, owner solana.PublicKey, leg nvdaCLMMLeg) (uint64, uint64, error) {
	if len(accounts) != 2 {
		return 0, 0, errors.New("local NVDAx preview omitted the user ATAs")
	}
	var balances [2]uint64
	for i, mint := range [2]string{leg.inputMint, leg.outputMint} {
		account := accounts[i]
		if account == nil || account.Owner != nvdaProgramForMint(mint).String() || len(account.Data) != 2 || account.Data[1] != "base64" {
			return 0, 0, errors.New("local NVDAx preview provided an invalid user token account")
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(account.Data[0])
		if err != nil || len(raw) < 165 || solana.PublicKey(raw[:32]) != key(mint) || solana.PublicKey(raw[32:64]) != owner || raw[108] != 1 {
			return 0, 0, errors.New("local NVDAx preview changed mint, owner or account state")
		}
		balances[i] = binary.LittleEndian.Uint64(raw[64:72])
	}
	return balances[0], balances[1], nil
}

func fundNVDAxWallet(t *testing.T, ctx context.Context, runtime localRuntime, owner solana.PublicKey) {
	t.Helper()
	_, err := solanaCall[json.RawMessage](ctx, runtime, "surfnet_setAccount", owner.String(), map[string]any{
		"lamports": uint64(nvdaInitialSOL), "owner": solana.SystemProgramID.String(), "executable": false,
	})
	if err != nil {
		t.Fatalf("fund ephemeral NVDAx wallet: %v", err)
	}
	for _, token := range []struct {
		mint   string
		amount uint64
	}{{usdcMint, nvdaInitialUSDC}, {nvdaMint, 0}} {
		_, err := solanaCall[json.RawMessage](ctx, runtime, "surfnet_setTokenAccount",
			owner.String(), token.mint, map[string]any{"amount": token.amount, "state": "initialized"}, nvdaProgramForMint(token.mint).String())
		if err != nil {
			t.Fatalf("provision the local NVDAx wallet ATA: %v", err)
		}
	}
}

func loadNVDAxLocalRuntime(t *testing.T, ctx context.Context) localRuntime {
	t.Helper()
	runtime := openLocalRuntime(t, ctx)
	programIDs := []string{jupiterProgram, nvdaCLMMProgram, solana.TokenProgramID.String(), solana.Token2022ProgramID.String()}
	opts := map[string]any{"encoding": "base64", "commitment": "confirmed", "dataSlice": map[string]int{"offset": 0, "length": 0}}
	programs, err := solanaCall[chainAccounts](ctx, runtime, "getMultipleAccounts", programIDs, opts)
	if err != nil || len(programs.Value) != len(programIDs) {
		t.Fatalf("read Jupiter, Raydium CLMM, SPL and Token-2022 executables: %v", err)
	}
	for i, account := range programs.Value {
		if account == nil || !account.Executable {
			t.Fatalf("required executable program is unavailable: %s", programIDs[i])
		}
	}
	accounts := []string{nvdaPool, nvdaConfig, nvdaObservation, nvdaBitmap, nvdaBuyTicks[0], nvdaBuyTicks[1], nvdaBuyTicks[2], nvdaSellTicks[1], nvdaSellTicks[2]}
	clmmCount := len(accounts)
	accounts = append(accounts, nvdaMint, nvdaTokenVault, usdcMint, nvdaUSDCVault, nvdaALT)
	observed, err := solanaCall[chainAccounts](ctx, runtime, "getMultipleAccounts", accounts, opts)
	if err != nil || len(observed.Value) != len(accounts) {
		t.Fatalf("read pinned NVDAx pool snapshot accounts: %v", err)
	}
	for i, account := range observed.Value {
		want := nvdaCLMMProgram
		switch i {
		case clmmCount, clmmCount + 1:
			want = solana.Token2022ProgramID.String()
		case clmmCount + 2, clmmCount + 3:
			want = solana.TokenProgramID.String()
		case clmmCount + 4:
			want = "AddressLookupTab1e1111111111111111111111111"
		}
		if account == nil || account.Executable || account.Lamports == 0 || account.Owner != want {
			t.Fatalf("required NVDAx fixture account is absent or has an invalid owner: %s", accounts[i])
		}
	}
	return runtime
}
