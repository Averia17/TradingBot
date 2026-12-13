package tests

import (
	"encoding/base64"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"
	"tradingbot/venue-quotes/internal/jupiter_wallet_setup"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestJupiterWalletSetupOnlyCreatesCanonicalAccounts(t *testing.T) {
	payer := solana.PublicKey{1}
	owner := solana.PublicKey{2}
	accounts, err := jupiter_wallet_setup.Accounts([]string{solana_balance.XStockNVDAMint, solana_balance.XStockTSLAMint})
	if err != nil {
		t.Fatal(err)
	}
	draft, err := jupiter_wallet_setup.DraftTransaction(payer, owner, accounts, solana.Hash{3})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.StdEncoding.DecodeString(draft)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := solana.TransactionFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if tx.Message.Header.NumRequiredSignatures != 1 || tx.Message.AccountKeys[0] != payer || len(tx.Signatures) != 1 ||
		tx.Signatures[0] != (solana.Signature{}) || len(tx.Message.Instructions) != len(accounts) {
		t.Fatalf("unexpected setup transaction: %+v", tx.Message.Header)
	}
	for i, ix := range tx.Message.Instructions {
		account := accounts[i]
		associated, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, account.Mint, account.Program)
		if err != nil {
			t.Fatal(err)
		}
		keys := tx.Message.AccountKeys
		if keys[ix.ProgramIDIndex] != solana.SPLAssociatedTokenAccountProgramID || len(ix.Data) != 1 || ix.Data[0] != 1 ||
			len(ix.Accounts) != 6 || keys[ix.Accounts[1]] != associated || keys[ix.Accounts[2]] != owner ||
			keys[ix.Accounts[3]] != account.Mint || keys[ix.Accounts[5]] != account.Program {
			t.Fatalf("instruction %d does not solely create the canonical token account", i)
		}
	}
}

func TestJupiterWalletSetupRejectsUnregisteredOrRepeatedMints(t *testing.T) {
	for _, mints := range [][]string{{solana.PublicKey{2}.String()}, {solana_balance.XStockNVDAMint, solana_balance.XStockNVDAMint}} {
		if _, err := jupiter_wallet_setup.Accounts(mints); err == nil {
			t.Fatal("invalid wallet setup scope was accepted")
		}
	}
}

func TestJupiterWalletSetup_XStockOnly(t *testing.T) {
	accounts, err := jupiter_wallet_setup.XStockAccounts([]string{
		solana_balance.XStockTSLAMint, solana_balance.XStockNVDAMint,
		"Xs3eBt7uRfJX8QUs4suhyU8p2M6DoUDrJyWBa8LLZsg", "XsCPL9dNWBMvFtTmwcCA5v3xWPSMEBCszbQdiLLq6aN",
		"XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp",
	})
	if err != nil || len(accounts) != 5 {
		t.Fatalf("expected the five selected xStock accounts, got %d: %v", len(accounts), err)
	}
	for i, symbol := range []string{"TSLAx", "NVDAx", "AMZNx", "GOOGLx", "AAPLx"} {
		if account := accounts[i]; account.Program != solana.Token2022ProgramID || solana_balance.XStockSymbol(account.Mint.String()) != symbol {
			t.Fatalf("unexpected account for %s: %+v", symbol, account)
		}
	}
}

func TestJupiterWalletSetup_AdditionalMintOnlyCreatesTokenAccount(t *testing.T) {
	const mint = "XsXcJ6GZ9kVnjqGsjBnktRcuwMBmvKWh8S93RefZ1rF"
	if _, err := jupiter_wallet_setup.Accounts([]string{mint}); err == nil {
		t.Fatal("account setup for a live portfolio accepted a setup-only mint")
	}
	if _, err := jupiter_wallet_setup.SetupOnlyAccounts([]string{mint, mint}); err == nil {
		t.Fatal("setup accepted a duplicate mint")
	}
	accounts, err := jupiter_wallet_setup.SetupOnlyAccounts([]string{mint})
	if err != nil {
		t.Fatal(err)
	}
	payer, owner, hash := solana.PublicKey{1}, solana.PublicKey{2}, solana.Hash{3}
	untagged := jupiter_wallet_setup.Account{Mint: accounts[0].Mint, Program: solana.Token2022ProgramID}
	if _, err := jupiter_wallet_setup.DraftTransaction(payer, owner, []jupiter_wallet_setup.Account{untagged}, hash); err == nil {
		t.Fatal("draft accepted an account outside the admitted setup")
	}
	draft, err := jupiter_wallet_setup.DraftTransaction(payer, owner, accounts, hash)
	if err != nil {
		t.Fatal(err)
	}
	tx, err := solana.TransactionFromBase64(draft)
	if err != nil {
		t.Fatal(err)
	}
	if len(tx.Message.Instructions) != 1 {
		t.Fatal("expected a single instruction")
	}
	ix := tx.Message.Instructions[0]
	if tx.Message.AccountKeys[ix.ProgramIDIndex] != solana.SPLAssociatedTokenAccountProgramID ||
		len(ix.Data) != 1 || ix.Data[0] != 1 {
		t.Fatal("expected only an idempotent associated token account instruction")
	}
}
