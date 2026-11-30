package jupiter_verify

import (
	"encoding/binary"
	"math"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
)

func TestVerifyBindsOnlyTheApprovedMessage(t *testing.T) {
	now := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	prepared, policy, _, wallet := routeFixture(t, now)
	verified, err := Verify(prepared, policy, now)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := verified.UnsignedTransaction()
	if err != nil {
		t.Fatal(err)
	}
	if len(tx.Signatures) != 1 || tx.Signatures[0] != (solana.Signature{}) {
		t.Fatal("verified transaction already signed")
	}
	expected, err := verified.BindSigned(signFixture(t, tx, wallet))
	if err != nil {
		t.Fatal(err)
	}
	if !expected.Valid() || expected.InputAccount != policy.AccountKeys[1] ||
		expected.OutputAccount != policy.AccountKeys[2] ||
		expected.InputAmount != "100" || expected.MinimumOutputAmount != "100" ||
		expected.MaximumFeeLamports != "5000" {
		t.Fatalf("unexpected settlement expectation %+v", expected)
	}
	tx.Message.RecentBlockhash[0]++
	if _, err := verified.BindSigned(signFixture(t, tx, wallet)); err == nil {
		t.Fatal("accepted a different message with a valid owner signature")
	}
	if _, err := verified.BindSigned(prepared.TransactionBase64); err == nil {
		t.Fatal("accepted an unsigned transaction")
	}
	fresh, err := verified.UnsignedTransaction()
	if err != nil || fresh.Message.RecentBlockhash == tx.Message.RecentBlockhash {
		t.Fatal("mutation escaped into verified bytes")
	}
}

func TestVerifyRejectsUnknownOrChangedRoutes(t *testing.T) {
	now := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		change func(*jupiter.PreparedSwap, *RoutePolicy, *solana.Transaction)
	}{
		{"expired policy", func(_ *jupiter.PreparedSwap, p *RoutePolicy, _ *solana.Transaction) { p.ExpiresAt = now }},
		{"expired provider order", func(s *jupiter.PreparedSwap, _ *RoutePolicy, _ *solana.Transaction) { s.ProviderExpiresAt = &now }},
		{"provider fee over cap", func(s *jupiter.PreparedSwap, _ *RoutePolicy, _ *solana.Transaction) { s.SignatureFeeLamports = "5001" }},
		{"rent", func(s *jupiter.PreparedSwap, _ *RoutePolicy, _ *solana.Transaction) { s.RentFeeLamports = "1" }},
		{"priority fee", func(s *jupiter.PreparedSwap, _ *RoutePolicy, _ *solana.Transaction) { s.PriorityFeeLamports = "1" }},
		{"policy above encoded floor", func(_ *jupiter.PreparedSwap, p *RoutePolicy, _ *solana.Transaction) { p.MinimumOutputAmount = "101" }},
		{"provider above encoded floor", func(s *jupiter.PreparedSwap, _ *RoutePolicy, _ *solana.Transaction) { s.MinOutAmount = "101" }},
		{"requested above encoded floor", func(s *jupiter.PreparedSwap, _ *RoutePolicy, _ *solana.Transaction) { s.RequestedMinOutAmount = "101" }},
		{"known metadata changed", func(s *jupiter.PreparedSwap, _ *RoutePolicy, _ *solana.Transaction) { s.OutAmount = "126" }},
		{"arithmetic cap", func(s *jupiter.PreparedSwap, p *RoutePolicy, tx *solana.Transaction) {
			s.SlippageBPS, p.MaximumSlippageBPS = 10_000, 10_000
			binary.LittleEndian.PutUint16(tx.Message.Instructions[0].Data[32:34], 10_000)
		}},
		{"incompatible USDC precision", func(_ *jupiter.PreparedSwap, p *RoutePolicy, _ *solana.Transaction) { p.InputDecimals = 9 }},
		{"route type", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) {
			tx.Message.Instructions[0].Data[12] = 45
		}},
		{"route split", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) {
			tx.Message.Instructions[0].Data[13] = 99
		}},
		{"route floor slippage", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) {
			tx.Message.Instructions[0].Data[32]++
		}},
		{"fee in bytes", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) {
			tx.Message.Instructions[0].Data[34] = 1
		}},
		{"trailing data", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) {
			tx.Message.Instructions[0].Data = append(tx.Message.Instructions[0].Data, 0)
		}},
		{"unapproved pool", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) { tx.Message.AccountKeys[3][0]++ }},
		{"wrong writable accounts", func(_ *jupiter.PreparedSwap, p *RoutePolicy, tx *solana.Transaction) {
			p.ReadonlyUnsignedAccounts = 7
			tx.Message.Header.NumReadonlyUnsignedAccounts = 7
		}},
		{"wrong ATA even if pinned", func(_ *jupiter.PreparedSwap, p *RoutePolicy, tx *solana.Transaction) {
			tx.Message.AccountKeys[2][0]++
			p.AccountKeys[2] = tx.Message.AccountKeys[2].String()
		}},
		{"wrong CPI program even if pinned", func(_ *jupiter.PreparedSwap, p *RoutePolicy, tx *solana.Transaction) {
			tx.Message.AccountKeys[11][0]++
			p.AccountKeys[11] = tx.Message.AccountKeys[11].String()
		}},
		{"fee destination even if pinned", func(_ *jupiter.PreparedSwap, p *RoutePolicy, tx *solana.Transaction) {
			p.InstructionAccounts[6] = 2
			tx.Message.Instructions[0].Accounts[6] = 2
		}},
		{"extra instruction", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) {
			tx.Message.Instructions = append(tx.Message.Instructions, tx.Message.Instructions[0])
		}},
		{"lookup table", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) {
			tx.Message.AddressTableLookups = solana.MessageAddressTableLookupSlice{{AccountKey: solana.PublicKey{25}, ReadonlyIndexes: []uint8{0}}}
		}},
		{"zero blockhash", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) {
			tx.Message.RecentBlockhash = solana.Hash{}
		}},
		{"preexisting signature", func(_ *jupiter.PreparedSwap, _ *RoutePolicy, tx *solana.Transaction) { tx.Signatures[0][0] = 1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prepared, policy, tx, _ := routeFixture(t, now)
			tt.change(&prepared, &policy, tx)
			var err error
			prepared.TransactionBase64, err = tx.ToBase64()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Verify(prepared, policy, now); err == nil {
				t.Fatal("accepted unsupported or changed transaction")
			}
		})
	}
}

func TestVerifyTermsRejectWrappedSOLBeforeDecoding(t *testing.T) {
	now := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	prepared, policy, _, _ := routeFixture(t, now)
	prepared.AssetMint = solana.WrappedSol.String()
	prepared.OutputMint, policy.OutputMint = prepared.AssetMint, prepared.AssetMint
	policy.OutputDecimals = 9
	if _, _, _, err := verifyTerms(prepared, policy, now); err == nil {
		t.Fatal("accepted wrapped SOL despite the unchanged ATA lamports requirement")
	}
}

func TestVerifyComputesConservativeFloorAtUint64Limit(t *testing.T) {
	now := time.Date(2026, 11, 30, 20, 0, 0, 0, time.UTC)
	prepared, policy, tx, _ := routeFixture(t, now)
	prepared.OutAmount = "18446744073709551615"
	prepared.SlippageBPS = 1
	prepared.MinOutAmount = "18444899399302180659"
	prepared.RequestedMinOutAmount = prepared.MinOutAmount
	binary.LittleEndian.PutUint64(tx.Message.Instructions[0].Data[24:32], math.MaxUint64)
	binary.LittleEndian.PutUint16(tx.Message.Instructions[0].Data[32:34], 1)
	var err error
	prepared.TransactionBase64, err = tx.ToBase64()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Verify(prepared, policy, now); err != nil {
		t.Fatal(err)
	}
	prepared.MinOutAmount = "18444899399302180660"
	if _, err := Verify(prepared, policy, now); err == nil {
		t.Fatal("accepted provider rounding above the conservative transaction floor")
	}
}

func routeFixture(t *testing.T, now time.Time) (jupiter.PreparedSwap, RoutePolicy, *solana.Transaction, *solana.Wallet) {
	t.Helper()
	wallet := solana.NewWallet()
	owner := wallet.PublicKey()
	jup := solana.MustPublicKeyFromBase58("JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4")
	cp := solana.MustPublicKeyFromBase58("CPMMoo8L3F4NbTegBCKVNunggL7H1ZpdTHKxQB5qKP1C")
	authority, _, err := solana.FindProgramAddress([][]byte{[]byte("vault_and_lp_mint_auth_seed")}, cp)
	if err != nil {
		t.Fatal(err)
	}
	event := solana.MustPublicKeyFromBase58("D8cy77BBepLMngZx6ZukaTff5hCt1HrWyKk3Hnd9oitf")
	input := solana.MustPublicKeyFromBase58("EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v")
	output := solana.PublicKey{42}
	inATA, _, err := solana.FindAssociatedTokenAddress(owner, input)
	if err != nil {
		t.Fatal(err)
	}
	outATA, _, err := solana.FindAssociatedTokenAddress(owner, output)
	if err != nil {
		t.Fatal(err)
	}
	keys := solana.PublicKeySlice{
		owner, inATA, outATA, {4}, {5}, {6}, {7},
		solana.TokenProgramID, output, event, jup, cp, authority, {14}, input,
	}
	indices := []uint16{7, 0, 1, 2, 10, 8, 10, 9, 10, 11, 0, 12, 13, 3, 1, 2, 4, 5, 7, 7, 14, 8, 6}
	data := []byte{229, 23, 203, 151, 122, 227, 173, 42, 1, 0, 0, 0, 46, 100, 0, 1}
	data = binary.LittleEndian.AppendUint64(data, 100)
	data = binary.LittleEndian.AppendUint64(data, 125)
	data = binary.LittleEndian.AppendUint16(data, 2000)
	data = append(data, 0)
	tx := &solana.Transaction{
		Signatures: []solana.Signature{{}},
		Message: solana.Message{
			Header:          solana.MessageHeader{NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: 8},
			RecentBlockhash: solana.Hash{8}, AccountKeys: keys,
			Instructions: []solana.CompiledInstruction{{ProgramIDIndex: 10, Accounts: indices, Data: data}},
		},
	}
	tx.Message.SetVersion(solana.MessageVersionV0)
	encoded, err := tx.ToBase64()
	if err != nil {
		t.Fatal(err)
	}
	providerExpiry := now.Add(time.Minute)
	prepared := jupiter.PreparedSwap{
		SchemaVersion: "1", State: "prepared", Network: "solana-mainnet", Router: "metis",
		Owner: owner.String(), Side: "BUY", AssetMint: output.String(), InputMint: input.String(), OutputMint: output.String(),
		InAmount: "100", OutAmount: "125", MinOutAmount: "100", RequestedMinOutAmount: "100", SlippageBPS: 2000,
		SignatureFeeLamports: "5000", PriorityFeeLamports: "0", RentFeeLamports: "0",
		TransactionBase64: encoded, LastValidBlockHeight: "3", ProviderRequestID: "fixture-order",
		RequestedAt: now.Add(-time.Second), ObservedAt: now, ProviderExpiresAt: &providerExpiry,
	}
	policy := RoutePolicy{
		Owner: owner.String(), InputMint: input.String(), OutputMint: output.String(), InputDecimals: 6,
		InputAmount: "100", MinimumOutputAmount: "100", MaximumFeeLamports: "5000", MaximumSlippageBPS: 2000,
		ReadonlyUnsignedAccounts: 8, InstructionAccounts: append([]uint16(nil), indices...),
		ExpiresAt: providerExpiry,
	}
	for _, key := range keys {
		policy.AccountKeys = append(policy.AccountKeys, key.String())
	}
	return prepared, policy, tx, wallet
}

func signFixture(t *testing.T, tx *solana.Transaction, wallet *solana.Wallet) string {
	t.Helper()
	if _, err := tx.Sign(func(key solana.PublicKey) *solana.PrivateKey {
		if key != wallet.PublicKey() {
			return nil
		}
		return &wallet.PrivateKey
	}); err != nil {
		t.Fatal(err)
	}
	encoded, err := tx.ToBase64()
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}
