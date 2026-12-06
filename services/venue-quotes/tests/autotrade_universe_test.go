package tests

import (
	"errors"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestSelectAutotradeWallet(t *testing.T) {
	const apple = "XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp"
	owner := solana.MustPublicKeyFromBase58(fixtureOwner)
	account := func(mint string, program solana.PublicKey, decimals uint8, amount string) solana_balance.TokenAccount {
		t.Helper()
		ata, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, solana.MustPublicKeyFromBase58(mint), program)
		if err != nil {
			t.Fatal(err)
		}
		return solana_balance.TokenAccount{Address: ata.String(), Mint: mint, Decimals: decimals, AmountRaw: amount, State: "initialized"}
	}
	slot := time.Unix(3600*10, 0).UTC()
	snapshot := solana_balance.Snapshot{
		Owner: owner.String(), Network: quotes.SolanaMainnet, Commitment: "finalized", ObservedAt: slot,
		Native: solana_balance.NativeSnapshot{Slot: 40, AmountLamports: "30000000"},
		TokenPrograms: []solana_balance.TokenProgramSnapshot{
			{ProgramID: solana.TokenProgramID.String(), Slot: 40, Accounts: []solana_balance.TokenAccount{
				account(usdcMint, solana.TokenProgramID, 6, "100000000"),
			}},
			{ProgramID: solana.Token2022ProgramID.String(), Slot: 40, Accounts: []solana_balance.TokenAccount{
				account(nvdaMint, solana.Token2022ProgramID, 8, "0"), account(apple, solana.Token2022ProgramID, 8, "0"),
			}},
		},
	}
	scope := []string{nvdaMint, apple}
	first, err := jupiter_autotrade.SelectWallet(snapshot, scope, slot)
	if err != nil || first.AssetMint != nvdaMint {
		t.Fatalf("wrong first asset: %+v, %v", first, err)
	}
	next, err := jupiter_autotrade.SelectWallet(snapshot, scope, slot.Add(time.Hour))
	if err != nil || next.AssetMint != apple || next.SnapshotSHA256 == first.SnapshotSHA256 {
		t.Fatalf("next asset was not independently bound: %+v, %v", next, err)
	}
	snapshot.TokenPrograms[1].Accounts[1].AmountRaw = "500"
	held, err := jupiter_autotrade.SelectWallet(snapshot, scope, slot)
	if err != nil || held.AssetMint != apple || held.NVDAx != 500 {
		t.Fatalf("existing position was not selected for review: %+v, %v", held, err)
	}
	snapshot.TokenPrograms[1].Accounts[0].AmountRaw = "1"
	if _, err := jupiter_autotrade.SelectWallet(snapshot, scope, slot); !errors.Is(err, jupiter_autotrade.ErrWalletNotReady) {
		t.Fatalf("ambiguous multi-position wallet was accepted: %v", err)
	}
}
