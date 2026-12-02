package tests

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"reflect"
	"sync/atomic"

	solana "github.com/solana-foundation/solana-go/v2"
	computebudget "github.com/solana-foundation/solana-go/v2/programs/compute-budget"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

// Only the upstream HTTP Build API is replaced in the direct RPC flow.
// Simulation, signing, durable submission, and settlement run locally.
type nvdaBuildFixture struct {
	legacy *nvdaXJupiterFixture
	chain  *solana_balance.Client
	calls  atomic.Int32
}

func (fixture *nvdaBuildFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet || r.URL.Path != "/swap/v2/build" || r.Header.Get("x-api-key") != fixtureAPIKey {
		fixture.legacy.fail(w, errors.New("direct flow attempted a non-Build upstream call"))
		return
	}
	query := r.URL.Query()
	amount, valid := quotes.PositiveAmount(query.Get("amount"))
	if !valid || amount > 10_000_000 {
		fixture.legacy.fail(w, errors.New("invalid Build fixture amount"))
		return
	}
	side := "BUY"
	if query.Get("inputMint") == nvdaMint {
		side = "SELL"
	}
	leg := fixture.legacy.leg(side, amount)
	expected := url.Values{
		"inputMint": {leg.inputMint}, "outputMint": {leg.outputMint}, "amount": {rawAmount(amount)},
		"taker": {fixture.legacy.owner.String()}, "slippageBps": {rawAmount(nvdaSlippageBPS)},
		"transactionVersion": {"0"}, "mode": {"fast"}, "dexes": {"Raydium CLMM"}, "wrapAndUnwrapSol": {"false"},
	}
	if !reflect.DeepEqual(query, expected) {
		fixture.legacy.fail(w, errors.New("invalid Build fixture query"))
		return
	}
	block, err := fixture.legacy.latestBlockhash(r.Context())
	if err != nil {
		fixture.legacy.fail(w, err)
		return
	}
	out, err := fixture.legacy.preview(r.Context(), leg, block.Blockhash)
	if err != nil {
		fixture.legacy.fail(w, err)
		return
	}
	swap, alt, err := nvdaBuildComponents(r.Context(), fixture.chain, fixture.legacy.owner, leg, out)
	if err != nil {
		fixture.legacy.fail(w, err)
		return
	}
	swapData, err := swap.Data()
	if err != nil {
		fixture.legacy.fail(w, err)
		return
	}
	accounts := make([]map[string]any, 0, len(swap.Accounts()))
	for _, account := range swap.Accounts() {
		accounts = append(accounts, map[string]any{"pubkey": account.PublicKey.String(), "isSigner": account.IsSigner, "isWritable": account.IsWritable})
	}
	fixture.calls.Add(1)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"inputMint": leg.inputMint, "outputMint": leg.outputMint, "inAmount": rawAmount(amount),
		"outAmount": rawAmount(out), "otherAmountThreshold": leg.minimumOutput(out), "swapMode": "ExactIn", "slippageBps": nvdaSlippageBPS,
		"transactionVersion": 0,
		"routePlan": []map[string]any{{
			"bps": 10_000, "swapInfo": map[string]string{
				"ammKey": nvdaPool, "label": "Raydium CLMM", "inputMint": leg.inputMint, "outputMint": leg.outputMint,
				"inAmount": rawAmount(amount), "outAmount": rawAmount(out),
			},
		}},
		"computeBudgetInstructions": []map[string]any{{
			"programId": solana.ComputeBudget.String(), "accounts": []any{},
			"data": base64.StdEncoding.EncodeToString(binary.LittleEndian.AppendUint64([]byte{3}, 0)),
		}},
		"swapInstruction": map[string]any{
			"programId": swap.ProgramID().String(), "accounts": accounts, "data": base64.StdEncoding.EncodeToString(swapData),
		},
		"addressesByLookupTableAddress": map[string][]string{nvdaALT: nvdaKeyStrings(alt)},
	})
}

func compileNVDAxBuildFixture(ctx context.Context, chain *solana_balance.Client, owner solana.PublicKey, leg nvdaCLMMLeg) (*solana.Transaction, error) {
	swap, alt, err := nvdaBuildComponents(ctx, chain, owner, leg, 1)
	if err != nil {
		return nil, err
	}
	return solana.NewTransaction([]solana.Instruction{
		computebudget.NewSetComputeUnitLimitInstruction(jupiter.BuildComputeUnitLimit).Build(),
		computebudget.NewSetComputeUnitPriceInstruction(0).Build(), swap,
	}, solana.Hash{}, solana.TransactionPayer(owner), solana.TransactionAddressTables(map[solana.PublicKey]solana.PublicKeySlice{key(nvdaALT): alt}))
}

func nvdaBuildComponents(ctx context.Context, chain *solana_balance.Client, owner solana.PublicKey,
	leg nvdaCLMMLeg, out uint64,
) (solana.Instruction, solana.PublicKeySlice, error) {
	leg.routeInstructionFormat = jupiter_verify.NVDAxRouteV2Format
	template, err := leg.candidate(owner, solana.Hash{}, out)
	if err != nil {
		return nil, nil, err
	}
	resolved, err := chain.ResolveLookupTables(ctx, template.Message)
	if err != nil {
		return nil, nil, err
	}
	alt, err := chain.LookupTableAddresses(ctx, key(nvdaALT))
	if err != nil {
		return nil, nil, err
	}
	static := len(template.Message.AccountKeys)
	readOnlyUnsigned := int(template.Message.Header.NumReadonlyUnsignedAccounts)
	keys := append(append(append(solana.PublicKeySlice{}, template.Message.AccountKeys...), resolved.Writable...), resolved.Readonly...)
	swap := template.Message.Instructions[2]
	accounts := make(solana.AccountMetaSlice, len(swap.Accounts))
	for i, index := range swap.Accounts {
		position := int(index)
		accounts[i] = &solana.AccountMeta{
			PublicKey: keys[position], IsSigner: position == 0,
			IsWritable: position < static-readOnlyUnsigned || (position >= static && position < static+len(resolved.Writable)),
		}
	}
	return solana.NewInstruction(keys[swap.ProgramIDIndex], accounts, swap.Data), alt, nil
}
