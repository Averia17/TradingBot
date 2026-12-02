package tests

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestLocalSolanaNVDAxFailedSettlement(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	runtime := loadNVDAxLocalRuntime(t, ctx)
	wallet, err := solana.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wallet)
	owner := wallet.PublicKey()
	fundNVDAxWallet(t, ctx, runtime, owner)
	chain, err := solana_balance.NewPinnedLoopback(runtime.endpoint, owner.String(), runtime.genesis)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.CloseIdleConnections)
	before, err := chain.Balances(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	minimumSlot := max(before.Native.Slot, before.TokenPrograms[0].Slot, before.TokenPrograms[1].Slot)
	fixture := newNVDAxJupiterFixture(runtime, owner)
	block, err := fixture.latestBlockhash(ctx)
	if err != nil {
		t.Fatal(err)
	}
	leg := nvdaBuyLeg(1_000_000)
	// This local-only candidate uses the real pinned CLMM route and a quote
	// whose slippage threshold exceeds the amount that the pool could deliver.
	const impossibleOutput = 100_000_000
	tx, err := leg.candidate(owner, block.Blockhash, impossibleOutput)
	if err != nil {
		t.Fatal(err)
	}
	lookup, err := chain.ResolveLookupTables(ctx, tx.Message)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Sign(func(public solana.PublicKey) *solana.PrivateKey {
		if public == owner {
			return &wallet
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	encoded, err := tx.ToBase64()
	if err != nil {
		t.Fatal(err)
	}
	signed, err := jupiter.ValidateSignedSwap(encoded, owner.String())
	if err != nil {
		t.Fatal(err)
	}
	input, output, err := leg.userATAs(owner)
	if err != nil {
		t.Fatal(err)
	}
	terms := solana_balance.SettlementExpectation{
		SignedTransactionSHA256: signed.SHA256,
		InputAccount:            input.String(), InputMint: leg.inputMint, InputDecimals: 6,
		OutputAccount: output.String(), OutputMint: leg.outputMint, OutputDecimals: 8,
		InputAmount: rawAmount(leg.amount), MinimumOutputAmount: leg.minimumOutput(impossibleOutput), MaximumFeeLamports: baseFeeLamports,
		LoadedAddresses: &solana_balance.SettlementLoadedAddresses{
			Writable: nvdaKeyStrings(lookup.Writable), Readonly: nvdaKeyStrings(lookup.Readonly),
		},
	}
	if !terms.MatchesSignedTransaction(encoded, signed.Signature, owner.String()) {
		t.Fatal("local fixture could not be reconciled before sending")
	}
	received, err := solanaCall[string](ctx, runtime, "sendTransaction", encoded, map[string]any{
		"encoding": "base64", "skipPreflight": true, "maxRetries": 0,
	})
	if err != nil || received != signed.Signature {
		t.Fatalf("local validator did not accept the failed-instruction test transaction: %v", err)
	}
	var proof solana_balance.FailedSettlement
	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	for {
		proof, err = chain.ObserveFailedSettlement(ctx, signed.Signature, terms, minimumSlot)
		if err == nil {
			break
		}
		if !errors.Is(err, solana_balance.ErrSettlementPending) && !errors.Is(err, solana_balance.ErrUnavailable) {
			t.Fatalf("local failed settlement returned %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("local transaction %s never produced a fee-only proof: %v", signed.Signature, err)
		case <-tick.C:
		}
	}
	if proof.GenesisHash != runtime.genesis || proof.FeeLamports != baseFeeLamports ||
		!proof.Matches(signed.Signature, signed.SHA256, terms.MaximumFeeLamports, minimumSlot) {
		t.Fatalf("unexpected local fee-only evidence: %+v", proof)
	}
	after, err := chain.Balances(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if min(after.Native.Slot, after.TokenPrograms[0].Slot, after.TokenPrograms[1].Slot) < proof.TransactionSlot ||
		before.Native.AmountLamports != rawAmount(nvdaInitialSOL) || after.Native.AmountLamports != rawAmount(nvdaInitialSOL-5_000) ||
		!slices.Equal(before.TokenPrograms[0].Accounts, after.TokenPrograms[0].Accounts) ||
		!slices.Equal(before.TokenPrograms[1].Accounts, after.TokenPrograms[1].Accounts) {
		t.Fatalf("local wallet balances did not reflect a fee-only rollback: before %+v, after %+v", before, after)
	}
	observed, err := solanaCall[struct {
		Meta struct {
			Error json.RawMessage `json:"err"`
			Logs  []string        `json:"logMessages"`
		} `json:"meta"`
	}](ctx, runtime, "getTransaction", signed.Signature, map[string]any{
		"encoding": "base64", "commitment": "finalized", "maxSupportedTransactionVersion": 0,
	})
	if err != nil || string(observed.Meta.Error) != `{"InstructionError":[2,{"Custom":6001}]}` ||
		!slices.Contains(observed.Meta.Logs, "Program "+nvdaCLMMProgram+" success") {
		t.Fatalf("local test did not reach the intended CLMM swap and Jupiter slippage guard: %s (%v)", observed.Meta.Error, err)
	}
	t.Logf("NVDAx finalized failure slot %d, signature %s, instruction failure %s, fee %s lamports, token balances unchanged",
		proof.TransactionSlot, proof.Signature, observed.Meta.Error, proof.FeeLamports)
}
