package solana_balance

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"
)

func TestObserveSettlementUsesExactTransactionBalances(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*settlementRPCFixture)
		want   error
	}{
		{name: "finalized fill"},
		{"not finalized", func(f *settlementRPCFixture) { f.status["confirmationStatus"] = "confirmed" }, ErrSettlementPending},
		{"unknown signature", func(f *settlementRPCFixture) { f.status = nil }, ErrSettlementPending},
		{"pruned transaction", func(f *settlementRPCFixture) { f.transaction = nil }, ErrUnavailable},
		{"wrong transaction slot", func(f *settlementRPCFixture) { f.transaction["slot"] = 43 }, ErrUnavailable},
		{"wrong wire version", func(f *settlementRPCFixture) { f.transaction["version"] = 1 }, ErrUnavailable},
		{"unsupported wire encoding", func(f *settlementRPCFixture) { f.transaction["transaction"].([]string)[1] = "base58" }, ErrUnavailable},
		{"unsolicited loaded accounts", func(f *settlementRPCFixture) {
			f.meta["loadedAddresses"] = map[string][]string{"writable": {testAccount}}
		}, ErrUnavailable},
		{"wrong approved hash", func(f *settlementRPCFixture) { f.expect.SignedTransactionSHA256 = strings.Repeat("a", 64) }, ErrSettlementMismatch},
		{"non-ATA expectation", func(f *settlementRPCFixture) { f.expect.InputAccount = testAccount }, ErrSettlementMismatch},
		{"wrong payer", func(f *settlementRPCFixture) { f.owner = testOwner }, ErrSettlementMismatch},
		{"wrong debit", func(f *settlementRPCFixture) { f.token("postTokenBalances", 0).amount = "18446744073709551600" }, ErrSettlementMismatch},
		{"too little output", func(f *settlementRPCFixture) { f.token("postTokenBalances", 1).amount = "124" }, ErrSettlementMismatch},
		{"fee exceeds limit", func(f *settlementRPCFixture) { f.expect.MaximumFeeLamports = "4999" }, ErrSettlementMismatch},
		{"unexpected native debit", func(f *settlementRPCFixture) { f.meta["postBalances"].([]uint64)[0]-- }, ErrSettlementMismatch},
		{"unexpected native token account credit", func(f *settlementRPCFixture) { f.meta["postBalances"].([]uint64)[f.inputIndex]++ }, ErrSettlementMismatch},
		{"unexpected token credit", func(f *settlementRPCFixture) { f.token("postTokenBalances", 2).amount = "51" }, ErrSettlementMismatch},
		{"token ownership change", func(f *settlementRPCFixture) { f.token("postTokenBalances", 2).owner = testOwner }, ErrSettlementMismatch},
		{"wrong program", func(f *settlementRPCFixture) { f.token("postTokenBalances", 1).program = token2022Program }, ErrSettlementMismatch},
		{"wrong decimals", func(f *settlementRPCFixture) { f.token("postTokenBalances", 1).decimals = 7 }, ErrSettlementMismatch},
		{"noncanonical amount", func(f *settlementRPCFixture) { f.token("postTokenBalances", 0).amount = "0100" }, ErrUnavailable},
		{"overflowing amount", func(f *settlementRPCFixture) { f.token("postTokenBalances", 0).amount = "18446744073709551616" }, ErrUnavailable},
		{"duplicate token index", func(f *settlementRPCFixture) { f.token("postTokenBalances", 1).index = f.inputIndex }, ErrUnavailable},
		{"payer token index", func(f *settlementRPCFixture) { f.token("postTokenBalances", 1).index = 0 }, ErrUnavailable},
		{"out-of-bounds index", func(f *settlementRPCFixture) { f.token("postTokenBalances", 1).index = 255 }, ErrUnavailable},
		{"missing token owner", func(f *settlementRPCFixture) { f.token("preTokenBalances", 1).owner = "" }, ErrUnavailable},
		{"missing token metadata", func(f *settlementRPCFixture) { delete(f.meta, "preTokenBalances") }, ErrUnavailable},
		{"missing input account evidence", func(f *settlementRPCFixture) {
			f.meta["postTokenBalances"] = f.meta["postTokenBalances"].([]*settlementFixtureToken)[1:]
		}, ErrUnavailable},
		{"closed token account", func(f *settlementRPCFixture) { f.meta["postBalances"].([]uint64)[f.inputIndex] = 0 }, ErrSettlementMismatch},
		{"finalized failure", func(f *settlementRPCFixture) { f.status["err"], f.meta["err"] = "AccountInUse", "AccountInUse" }, ErrSettlementFailed},
		{"conflicting failure", func(f *settlementRPCFixture) { f.meta["err"] = "AccountInUse" }, ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSettlementRPCFixture(t)
			if test.change != nil {
				test.change(&f)
			}
			client := transactionClient(t, f.respond)
			client.owner = f.owner
			got, err := client.ObserveSettlement(t.Context(), f.signature, f.expect)
			if !errors.Is(err, test.want) {
				t.Fatalf("settlement error = %v, want %v", err, test.want)
			}
			if test.want != nil {
				if got != (Settlement{}) {
					t.Fatalf("error yielded settlement %+v", got)
				}
				return
			}
			if got.Signature != f.signature || got.SignedTransactionSHA256 != f.expect.SignedTransactionSHA256 ||
				got.TransactionSlot != 44 || got.ContextSlot != 45 || got.InputAmount != "20" ||
				got.OutputAmount != "25" || got.FeeLamports != "5000" || got.ObservedAt.IsZero() {
				t.Fatalf("unexpected settlement %+v", got)
			}
		})
	}
}

func TestSettlementExpectationRejectsNoncanonicalTermsBeforeRPC(t *testing.T) {
	f := newSettlementRPCFixture(t)
	if !f.expect.Valid() {
		t.Fatal("valid terms rejected")
	}
	for _, change := range []func(*SettlementExpectation){
		func(e *SettlementExpectation) { e.SignedTransactionSHA256 = strings.Repeat("A", 64) },
		func(e *SettlementExpectation) { e.InputMint = solana.WrappedSol.String() },
		func(e *SettlementExpectation) { e.InputAccount = e.OutputAccount },
		func(e *SettlementExpectation) { e.InputMint = e.OutputMint },
		func(e *SettlementExpectation) { e.OutputAccount = "1" },
		func(e *SettlementExpectation) { e.InputAmount = "+20" },
		func(e *SettlementExpectation) { e.MinimumOutputAmount = "00" },
		func(e *SettlementExpectation) { e.MaximumFeeLamports = "18446744073709551616" },
	} {
		invalid := f.expect
		change(&invalid)
		if invalid.Valid() {
			t.Fatal("invalid terms accepted")
		}
	}
	client := transactionClient(t, func(string, []json.RawMessage) string {
		t.Error("invalid expectation or signature reached an observation RPC")
		return `null`
	})
	if got, err := client.ObserveSettlement(t.Context(), "not-a-signature", f.expect); got != (Settlement{}) || !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("invalid signature gave %+v, %v", got, err)
	}
}

func TestSettlementExpectationMatchesOnlySupportedSignedTransaction(t *testing.T) {
	valid := newSettlementRPCFixture(t)
	check := func(f settlementRPCFixture) bool {
		return f.expect.MatchesSignedTransaction(f.transaction["transaction"].([]string)[0], f.signature, f.owner)
	}
	if !check(valid) {
		t.Fatal("supported signed transaction rejected")
	}
	invalid := valid
	invalid.expect.InputAccount = testAccount
	if check(invalid) {
		t.Fatal("signed transaction accepted for a different wallet account")
	}
	readonly := newSettlementRPCFixture(t, func(message *solana.Message) {
		message.Header.NumReadonlyUnsignedAccounts = uint8(len(message.AccountKeys) - 1)
	})
	if check(readonly) {
		t.Fatal("signed transaction accepted with readonly wallet accounts")
	}
	withLookup := newSettlementRPCFixture(t, func(message *solana.Message) {
		message.SetAddressTableLookups([]solana.MessageAddressTableLookup{{
			AccountKey: solana.NewWallet().PublicKey(), WritableIndexes: []uint8{0},
		}})
	})
	if check(withLookup) {
		t.Fatal("signed transaction accepted with address table lookups")
	}
}

func TestObserveNVDAxSettlementResolvesAndChecksLoadedAccounts(t *testing.T) {
	for _, test := range []struct {
		name   string
		sell   bool
		change func(*settlementRPCFixture)
		match  bool
		want   error
	}{
		{name: "buy", match: true},
		{name: "sell", sell: true, match: true},
		{name: "missing approval lookup addresses", change: func(f *settlementRPCFixture) {
			f.expect.LoadedAddresses = nil
		}, want: ErrSettlementMismatch},
		{name: "wrong approved lookup count", change: func(f *settlementRPCFixture) {
			f.expect.LoadedAddresses.Writable = f.expect.LoadedAddresses.Writable[:1]
		}, want: ErrSettlementMismatch},
		{name: "duplicate approved keys", change: func(f *settlementRPCFixture) {
			f.expect.LoadedAddresses.Readonly[0] = f.expect.LoadedAddresses.Writable[0]
		}, want: ErrSettlementMismatch},
		{name: "loaded keys duplicate static payer", change: func(f *settlementRPCFixture) {
			f.expect.LoadedAddresses.Readonly[0] = f.owner
		}, want: ErrSettlementMismatch},
		{name: "wrong approved lookup order", change: func(f *settlementRPCFixture) {
			keys := f.expect.LoadedAddresses.Writable
			keys[0], keys[1] = keys[1], keys[0]
		}, match: true, want: ErrSettlementMismatch},
		{name: "missing transaction metadata lookup", change: func(f *settlementRPCFixture) {
			delete(f.meta, "loadedAddresses")
		}, match: true, want: ErrUnavailable},
		{name: "wrong transaction metadata lookup order", change: func(f *settlementRPCFixture) {
			keys := f.meta["loadedAddresses"].(SettlementLoadedAddresses).Writable
			keys[0], keys[1] = keys[1], keys[0]
		}, match: true, want: ErrUnavailable},
		{name: "lookup observations predate finality", change: func(f *settlementRPCFixture) {
			f.lookupSlot = 43
		}, match: true, want: ErrUnavailable},
		{name: "wrong actual token program", change: func(f *settlementRPCFixture) {
			f.token("postTokenBalances", 1).program = tokenProgram
		}, match: true, want: ErrSettlementMismatch},
		{name: "wrong actual raw decimals", change: func(f *settlementRPCFixture) {
			f.token("postTokenBalances", 1).decimals = 6
		}, match: true, want: ErrSettlementMismatch},
		{name: "unrecognized mint precision", change: func(f *settlementRPCFixture) {
			f.expect.OutputDecimals = 9
		}, want: ErrSettlementMismatch},
		{name: "unrecognized asset", change: func(f *settlementRPCFixture) {
			f.expect.OutputMint = XStockTSLAMint
		}, want: ErrSettlementMismatch},
		{name: "unexpected owner token account", change: func(f *settlementRPCFixture) {
			f.token("preTokenBalances", 2).owner = f.owner
			f.token("postTokenBalances", 2).owner = f.owner
		}, match: true, want: ErrSettlementMismatch},
		{name: "unexpected native amount in loaded account", change: func(f *settlementRPCFixture) {
			f.meta["postBalances"].([]uint64)[f.token("postTokenBalances", 2).index]++
		}, match: true, want: ErrSettlementMismatch},
		{name: "truncated native balances", change: func(f *settlementRPCFixture) {
			values := f.meta["postBalances"].([]uint64)
			f.meta["postBalances"] = values[:len(values)-1]
		}, match: true, want: ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newXStockSettlementRPCFixture(t, test.sell)
			if test.change != nil {
				test.change(&f)
			}
			encoded := f.transaction["transaction"].([]string)[0]
			if match := f.expect.MatchesSignedTransaction(encoded, f.signature, f.owner); match != test.match {
				t.Fatalf("signed compatibility = %t, want %t", match, test.match)
			}
			client := transactionClient(t, f.respond)
			client.owner = f.owner
			got, err := client.ObserveSettlement(t.Context(), f.signature, f.expect)
			if !errors.Is(err, test.want) {
				t.Fatalf("settlement error = %v, want %v", err, test.want)
			}
			if test.want != nil {
				if got != (Settlement{}) {
					t.Fatalf("error yielded settlement %+v", got)
				}
				return
			}
			if got.Signature != f.signature || got.SignedTransactionSHA256 != f.expect.SignedTransactionSHA256 ||
				got.TransactionSlot != 44 || got.ContextSlot != 45 || got.InputAmount != "20" ||
				got.OutputAmount != "25" || got.FeeLamports != "5000" || got.ObservedAt.IsZero() {
				t.Fatalf("unexpected settlement %+v", got)
			}
		})
	}
}

type settlementFixtureToken struct {
	index           int
	owner, mint     string
	program, amount string
	decimals        uint8
}

func (entry *settlementFixtureToken) MarshalJSON() ([]byte, error) {
	return json.Marshal(map[string]any{
		"accountIndex": entry.index, "owner": entry.owner, "mint": entry.mint, "programId": entry.program,
		"uiTokenAmount": map[string]any{"amount": entry.amount, "decimals": entry.decimals, "uiAmount": 1.5},
	})
}

type settlementRPCFixture struct {
	t                         *testing.T
	owner, signature          string
	status, transaction, meta map[string]any
	expect                    SettlementExpectation
	inputIndex                int
	lookupID                  solana.PublicKey
	lookupSlot                uint64
	lookup                    map[string]any
}

func (f *settlementRPCFixture) token(side string, index int) *settlementFixtureToken {
	return f.meta[side].([]*settlementFixtureToken)[index]
}

func (f *settlementRPCFixture) respond(method string, params []json.RawMessage) string {
	var result map[string]any
	switch method {
	case "getSignatureStatuses":
		if len(params) != 2 || string(params[0]) != `["`+f.signature+`"]` || string(params[1]) != `{"searchTransactionHistory":true}` {
			f.t.Errorf("unexpected signature request %s", params)
		}
		result = map[string]any{"context": map[string]any{"slot": 45}, "value": []any{f.status}}
	case "getTransaction":
		if len(params) != 2 || string(params[0]) != `"`+f.signature+`"` {
			f.t.Errorf("unexpected transaction request %s", params)
		} else {
			var opts struct {
				Commitment string `json:"commitment"`
				Encoding   string `json:"encoding"`
				Version    *uint8 `json:"maxSupportedTransactionVersion"`
			}
			if json.Unmarshal(params[1], &opts) != nil || opts.Commitment != "finalized" || opts.Encoding != "base64" || opts.Version == nil || *opts.Version != 0 {
				f.t.Errorf("unexpected transaction options %s", params[1])
			}
		}
		result = f.transaction
	case "getMultipleAccounts":
		if f.lookup == nil || len(params) != 2 || string(params[0]) != `["`+f.lookupID.String()+`"]` ||
			string(params[1]) != `{"commitment":"finalized","encoding":"base64"}` {
			f.t.Errorf("unexpected lookup accounts request %s", params)
		}
		result = map[string]any{"context": map[string]any{"slot": f.lookupSlot}, "value": []any{f.lookup}}
	default:
		f.t.Errorf("unexpected RPC method %s", method)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		f.t.Errorf("encode RPC fixture: %v", err)
	}
	return string(raw)
}

func newXStockSettlementRPCFixture(t *testing.T, sell bool) settlementRPCFixture {
	t.Helper()
	owner := solana.NewWallet()
	usdc := solana.MustPublicKeyFromBase58("EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v")
	nvda := solana.MustPublicKeyFromBase58(XStockNVDAMint)
	usdcATA, _, err := solana.FindAssociatedTokenAddressWithProgram(owner.PublicKey(), usdc, solana.TokenProgramID)
	if err != nil {
		t.Fatal(err)
	}
	nvdaATA, _, err := solana.FindAssociatedTokenAddressWithProgram(owner.PublicKey(), nvda, solana.Token2022ProgramID)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := solana.NewTransaction([]solana.Instruction{solana.NewInstruction(solana.Token2022ProgramID,
		solana.AccountMetaSlice{solana.Meta(usdcATA).WRITE(), solana.Meta(nvdaATA).WRITE()},
		[]byte("synthetic settlement fixture"),
	)}, solana.Hash{1}, solana.TransactionPayer(owner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	lookupID := solana.NewWallet().PublicKey()
	writableFirst, writableSecond, readonly := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	tx.Message.SetAddressTableLookups([]solana.MessageAddressTableLookup{{
		AccountKey: lookupID, WritableIndexes: []uint8{2, 0}, ReadonlyIndexes: []uint8{1},
	}})
	if _, err := tx.Sign(func(pubkey solana.PublicKey) *solana.PrivateKey {
		if pubkey == owner.PublicKey() {
			return &owner.PrivateKey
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
	input := settlementFixtureToken{index: slices.Index(tx.Message.AccountKeys, usdcATA), owner: owner.PublicKey().String(), mint: usdc.String(), program: tokenProgram, decimals: 6}
	output := settlementFixtureToken{index: slices.Index(tx.Message.AccountKeys, nvdaATA), owner: owner.PublicKey().String(), mint: nvda.String(), program: token2022Program, decimals: 8}
	inputAccount, outputAccount := usdcATA.String(), nvdaATA.String()
	if sell {
		input, output = output, input
		inputAccount, outputAccount = outputAccount, inputAccount
	}
	token := func(entry settlementFixtureToken, amount string) *settlementFixtureToken {
		entry.amount = amount
		return &entry
	}
	vault := output
	vault.owner, vault.index = testOwner, len(tx.Message.AccountKeys)
	keys := SettlementLoadedAddresses{Writable: []string{writableFirst.String(), writableSecond.String()}, Readonly: []string{readonly.String()}}
	lamports := func(payer uint64) []uint64 {
		values := make([]uint64, len(tx.Message.AccountKeys)+3)
		values[0], values[input.index], values[output.index], values[vault.index] = payer, 2_039_280, 2_100_000, 2_100_000
		return values
	}
	meta := map[string]any{
		"err": nil, "fee": 5000,
		"preBalances": lamports(1_000_000), "postBalances": lamports(995_000),
		"preTokenBalances":  []*settlementFixtureToken{token(input, "120"), token(output, "0"), token(vault, "999")},
		"postTokenBalances": []*settlementFixtureToken{token(input, "100"), token(output, "25"), token(vault, "974")},
		"loadedAddresses":   SettlementLoadedAddresses{Writable: slices.Clone(keys.Writable), Readonly: slices.Clone(keys.Readonly)},
	}
	return settlementRPCFixture{
		t: t, owner: owner.PublicKey().String(), signature: tx.Signatures[0].String(),
		status: map[string]any{"slot": 44, "confirmationStatus": "finalized", "err": nil}, meta: meta,
		transaction: map[string]any{"slot": 44, "version": 0, "transaction": []string{base64.StdEncoding.EncodeToString(raw), "base64"}, "meta": meta},
		lookupID:    lookupID, lookupSlot: 47, lookup: lookupTableAccount(42, 0, writableSecond, readonly, writableFirst),
		expect: SettlementExpectation{
			SignedTransactionSHA256: hex.EncodeToString(digest[:]), InputAccount: inputAccount, InputMint: input.mint, InputDecimals: input.decimals,
			OutputAccount: outputAccount, OutputMint: output.mint, OutputDecimals: output.decimals,
			InputAmount: "20", MinimumOutputAmount: "25", MaximumFeeLamports: "5000", LoadedAddresses: &keys,
		},
	}
}

func newSettlementRPCFixture(t *testing.T, modifyMessage ...func(*solana.Message)) settlementRPCFixture {
	t.Helper()
	owner := solana.NewWallet()
	inputMint, outputMint, extraMint := solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey(), solana.NewWallet().PublicKey()
	ata := func(mint solana.PublicKey) solana.PublicKey {
		account, _, err := solana.FindAssociatedTokenAddress(owner.PublicKey(), mint)
		if err != nil {
			t.Fatal(err)
		}
		return account
	}
	input, output, extra := ata(inputMint), ata(outputMint), ata(extraMint)
	instruction := solana.NewInstruction(solana.TokenProgramID, solana.AccountMetaSlice{
		solana.Meta(input).WRITE(), solana.Meta(output).WRITE(), solana.Meta(extra).WRITE(),
	}, []byte("synthetic settlement fixture"))
	tx, err := solana.NewTransaction([]solana.Instruction{instruction}, solana.Hash{1}, solana.TransactionPayer(owner.PublicKey()))
	if err != nil {
		t.Fatal(err)
	}
	tx.Message.SetVersion(solana.MessageVersionV0)
	for _, modify := range modifyMessage {
		modify(&tx.Message)
	}
	if _, err := tx.Sign(func(pubkey solana.PublicKey) *solana.PrivateKey {
		if pubkey == owner.PublicKey() {
			return &owner.PrivateKey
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
	ownerAddress := owner.PublicKey().String()
	index := func(key solana.PublicKey) int { return slices.Index(tx.Message.AccountKeys, key) }
	token := func(key, mint solana.PublicKey, amount string) *settlementFixtureToken {
		return &settlementFixtureToken{index: index(key), owner: ownerAddress, mint: mint.String(), program: tokenProgram, amount: amount, decimals: 6}
	}
	lamports := func(payer uint64) []uint64 {
		values := make([]uint64, len(tx.Message.AccountKeys))
		values[0] = payer
		for _, key := range []solana.PublicKey{input, output, extra} {
			values[index(key)] = 2_039_280
		}
		return values
	}
	meta := map[string]any{
		"err": nil, "fee": 5000,
		"preBalances": lamports(1_000_000), "postBalances": lamports(995_000),
		"preTokenBalances": []*settlementFixtureToken{
			token(input, inputMint, "18446744073709551615"), token(output, outputMint, "100"), token(extra, extraMint, "50"),
		},
		"postTokenBalances": []*settlementFixtureToken{
			token(input, inputMint, "18446744073709551595"), token(output, outputMint, "125"), token(extra, extraMint, "50"),
		},
	}
	return settlementRPCFixture{
		t: t, owner: ownerAddress, signature: tx.Signatures[0].String(), meta: meta, inputIndex: index(input),
		status: map[string]any{"slot": 44, "confirmationStatus": "finalized", "err": nil},
		transaction: map[string]any{
			"slot": 44, "version": 0, "transaction": []string{base64.StdEncoding.EncodeToString(raw), "base64"}, "meta": meta,
		},
		expect: SettlementExpectation{
			SignedTransactionSHA256: hex.EncodeToString(digest[:]), InputAccount: input.String(), InputMint: inputMint.String(), InputDecimals: 6,
			OutputAccount: output.String(), OutputMint: outputMint.String(), OutputDecimals: 6,
			InputAmount: "20", MinimumOutputAmount: "25", MaximumFeeLamports: "5000",
		},
	}
}
