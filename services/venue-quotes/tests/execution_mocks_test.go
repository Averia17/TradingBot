package tests

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/solana_balance"
)

type executionSwap struct {
	approval        jupiter_execution.Approval
	public          ed25519.PublicKey
	private         ed25519.PrivateKey
	wire, signature string
	blockhash       string
	input, output   int
	accountCount    int
	lookupTable     solana.PublicKey
}

func newExecutionSwap(t *testing.T, direct bool) executionSwap {
	t.Helper()
	wallet := solana.NewWallet()
	t.Cleanup(func() { clear(wallet.PrivateKey) })
	owner := wallet.PublicKey()
	pub, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { clear(private) })
	approval := jupiter_execution.Approval{
		SchemaVersion: "2", Network: "solana-mainnet", Owner: owner.String(), IntentID: buyIntent, ReservationID: buyReservation,
		PolicySHA256: strings.Repeat("1", 64), LastValidBlockHeight: "100", ExpiresAt: time.Now().UTC().Add(time.Minute),
		ProviderRequestID: "test-order",
	}
	outputMint, outputDecimals, outputProgram := usdtMint, uint8(6), solana.TokenProgramID
	if direct {
		approval.SchemaVersion, approval.ExecutionTransport, approval.ProviderRequestID = "3", jupiter.SolanaRPCTransport, ""
		outputMint, outputDecimals, outputProgram = solana_balance.XStockNVDAMint, 8, solana.Token2022ProgramID
	}
	input, _, err := solana.FindAssociatedTokenAddress(owner, key(usdcMint))
	if err != nil {
		t.Fatal(err)
	}
	output, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, key(outputMint), outputProgram)
	if err != nil {
		t.Fatal(err)
	}
	expectation := &solana_balance.SettlementExpectation{
		InputAccount: input.String(), InputMint: usdcMint, InputDecimals: 6,
		OutputAccount: output.String(), OutputMint: outputMint, OutputDecimals: outputDecimals,
		InputAmount: "20", MinimumOutputAmount: "25", MaximumFeeLamports: "5000",
	}
	accounts := solana.AccountMetaSlice{solana.Meta(input).WRITE(), solana.Meta(output).WRITE()}
	options := []solana.TransactionOption{solana.TransactionPayer(owner)}
	var lookupTable solana.PublicKey
	if direct {
		lookupAddress := solana.NewWallet().PublicKey()
		lookupTable = solana.NewWallet().PublicKey()
		accounts = append(accounts, solana.Meta(lookupAddress))
		options = append(options, solana.TransactionAddressTables(map[solana.PublicKey]solana.PublicKeySlice{lookupTable: {lookupAddress}}))
		expectation.LoadedAddresses = &solana_balance.SettlementLoadedAddresses{
			Writable: []string{}, Readonly: []string{lookupAddress.String()},
		}
	}
	blockhash := solana.Hash{1}
	instruction := solana.NewInstruction(solana.TokenProgramID, accounts, []byte{1, 2, 3, 4})
	tx, err := solana.NewTransaction([]solana.Instruction{instruction}, blockhash, options...)
	if err != nil {
		t.Fatal(err)
	}
	tx.Message.SetVersion(solana.MessageVersionV0)
	if _, err := tx.Sign(func(pubkey solana.PublicKey) *solana.PrivateKey {
		if pubkey == owner {
			return &wallet.PrivateKey
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	approval.SignedTransactionSHA256 = hex.EncodeToString(digest[:])
	expectation.SignedTransactionSHA256 = approval.SignedTransactionSHA256
	approval.Settlement = expectation
	accountCount := len(tx.Message.AccountKeys)
	if direct {
		accountCount += len(expectation.LoadedAddresses.Readonly)
	}
	return executionSwap{
		approval: approval, public: pub, private: private, wire: base64.StdEncoding.EncodeToString(raw),
		signature: tx.Signatures[0].String(), blockhash: blockhash.String(), accountCount: accountCount, lookupTable: lookupTable,
		input: slices.Index(tx.Message.AccountKeys, input), output: slices.Index(tx.Message.AccountKeys, output),
	}
}

func (swap executionSwap) request(t *testing.T, approval jupiter_execution.Approval) jupiter_execution.Request {
	t.Helper()
	raw, err := json.Marshal(approval)
	if err != nil {
		t.Fatal(err)
	}
	return jupiter_execution.Request{
		Approval:          base64.StdEncoding.EncodeToString(raw),
		ApprovalSignature: base64.StdEncoding.EncodeToString(ed25519.Sign(swap.private, jupiter_execution.ApprovalMessage(raw))),
		SignedTransaction: swap.wire,
	}
}

func mockExecute(t *testing.T, swap executionSwap, sends *atomic.Int32, started chan<- struct{}, release <-chan struct{}) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Transaction string `json:"signedTransaction"`
			RequestID   string `json:"requestId"`
			Height      string `json:"lastValidBlockHeight"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/swap/v2/execute" || r.Header.Get("x-api-key") != fixtureAPIKey ||
			json.NewDecoder(r.Body).Decode(&payload) != nil || payload.Transaction != swap.wire ||
			payload.RequestID != swap.approval.ProviderRequestID || payload.Height != swap.approval.LastValidBlockHeight {
			t.Error("unexpected Jupiter execution request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if sends.Add(1) != 1 {
			t.Error("replayed attempt reached Jupiter")
			w.WriteHeader(http.StatusConflict)
			return
		}
		close(started)
		select {
		case <-release:
			fmt.Fprint(w, `{"code":-1001,"status":"Failed"}`)
		case <-r.Context().Done():
		}
	}
}

const instructionFailure = `{"InstructionError":[0,{"Custom":7}]}`

func (swap executionSwap) rpcResponse(t *testing.T, finalized *atomic.Bool, failed bool, send func() string) func(*http.Request, string, []json.RawMessage) string {
	t.Helper()
	return func(_ *http.Request, method string, params []json.RawMessage) string {
		switch {
		case method == "getBlockHeight" && len(params) == 1 && string(params[0]) == `{"commitment":"confirmed"}`:
			return "99"
		case method == "isBlockhashValid" && len(params) == 2 && string(params[0]) == fmt.Sprintf("%q", swap.blockhash) &&
			string(params[1]) == `{"commitment":"confirmed"}`:
			return `{"context":{"slot":44},"value":true}`
		case method == "getSignatureStatuses" && len(params) == 2 && string(params[0]) == `["`+swap.signature+`"]`:
			if finalized.Load() {
				if failed {
					return `{"context":{"slot":45},"value":[{"slot":44,"confirmationStatus":"finalized","err":` + instructionFailure + `}]}`
				}
				return `{"context":{"slot":45},"value":[{"slot":44,"confirmationStatus":"finalized","err":null}]}`
			}
			return `{"context":{"slot":45},"value":[null]}`
		case method == "getTransaction" && len(params) == 2 && string(params[0]) == fmt.Sprintf("%q", swap.signature):
			return swap.settlementResult(t, failed)
		case method == "getMultipleAccounts" && !swap.lookupTable.IsZero() && len(params) == 2 &&
			string(params[0]) == fmt.Sprintf("[%q]", swap.lookupTable):
			var account [56 + 32]byte
			binary.LittleEndian.PutUint32(account[:4], 1)
			binary.LittleEndian.PutUint64(account[4:12], math.MaxUint64)
			address := key(swap.approval.Settlement.LoadedAddresses.Readonly[0])
			copy(account[56:], address[:])
			return fmt.Sprintf(`{"context":{"slot":45},"value":[{"owner":%q,"lamports":1,"executable":false,"data":[%q,"base64"]}]}`,
				solana.AddressLookupTableProgramID, base64.StdEncoding.EncodeToString(account[:]))
		case method == "sendTransaction" && send != nil && len(params) == 2 && string(params[0]) == fmt.Sprintf("%q", swap.wire):
			return send()
		}
		t.Errorf("unexpected execution RPC method %s", method)
		return ""
	}
}

func (swap executionSwap) settlementResult(t *testing.T, failed bool) string {
	t.Helper()
	token := func(index int, mint, program string, decimals uint8, amount string) map[string]any {
		return map[string]any{
			"accountIndex": index, "owner": swap.approval.Owner, "mint": mint, "programId": program,
			"uiTokenAmount": map[string]any{"amount": amount, "decimals": decimals},
		}
	}
	lamports := func(payer uint64) []uint64 {
		values := make([]uint64, swap.accountCount)
		values[0], values[swap.input], values[swap.output] = payer, 2_039_280, 2_039_280
		return values
	}
	expected := swap.approval.Settlement
	outputProgram := tokenProgram
	if expected.LoadedAddresses != nil {
		outputProgram = solana.Token2022ProgramID.String()
	}
	preTokens := []any{token(swap.input, usdcMint, tokenProgram, 6, largestAmount), token(swap.output, expected.OutputMint, outputProgram, expected.OutputDecimals, "100")}
	postTokens := []any{token(swap.input, usdcMint, tokenProgram, 6, "18446744073709551595"), token(swap.output, expected.OutputMint, outputProgram, expected.OutputDecimals, "125")}
	txError := json.RawMessage("null")
	if failed {
		txError, postTokens = json.RawMessage(instructionFailure), preTokens
	}
	meta := map[string]any{
		"err": txError, "fee": 5000,
		"preBalances": lamports(1_000_000), "postBalances": lamports(995_000),
		"preTokenBalances": preTokens, "postTokenBalances": postTokens,
	}
	if expected.LoadedAddresses != nil {
		meta["loadedAddresses"] = expected.LoadedAddresses
	}
	raw, err := json.Marshal(map[string]any{
		"slot": 44, "version": 0, "transaction": []string{swap.wire, "base64"}, "meta": meta,
	})
	if err != nil {
		t.Errorf("serialize settlement RPC response: %v", err)
	}
	return string(raw)
}
