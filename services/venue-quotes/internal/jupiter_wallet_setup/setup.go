// Package jupiter_wallet_setup builds unsigned canonical token account setup transactions.
package jupiter_wallet_setup

import (
	"errors"
	"slices"

	solana "github.com/solana-foundation/solana-go/v2"
	ata "github.com/solana-foundation/solana-go/v2/programs/associated-token-account"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const BatchSize = 6

type Account struct {
	Mint      solana.PublicKey
	Program   solana.PublicKey
	setupOnly bool
}

func Accounts(mints []string) ([]Account, error) {
	xstocks, err := XStockAccounts(mints)
	if err != nil {
		return nil, err
	}
	settlement := Account{Mint: solana.MustPublicKeyFromBase58(jupiter_autotrade.USDCMint), Program: solana.TokenProgramID}
	return append([]Account{settlement}, xstocks...), nil
}

func XStockAccounts(mints []string) ([]Account, error) {
	if len(mints) == 0 || len(mints) > 16 {
		return nil, errors.New("wallet setup requires one to sixteen approved xStocks")
	}
	return xStockAccounts(mints, false)
}

func SetupOnlyAccounts(mints []string) ([]Account, error) {
	if len(mints) == 0 {
		return nil, errors.New("wallet setup requires at least one approved xStock")
	}
	return xStockAccounts(mints, true)
}

func xStockAccounts(mints []string, allowSetupOnly bool) ([]Account, error) {
	accounts := make([]Account, 0, len(mints))
	for i, mint := range mints {
		setupOnly := allowSetupOnly && setupOnlySymbols[mint] != ""
		if !(solana_balance.IsXStockMint(mint) || setupOnly) || slices.Contains(mints[:i], mint) {
			return nil, errors.New("wallet setup only supports distinct approved xStocks")
		}
		accounts = append(accounts, Account{
			Mint: solana.MustPublicKeyFromBase58(mint), Program: solana.Token2022ProgramID, setupOnly: setupOnly,
		})
	}
	return accounts, nil
}

func DraftTransaction(payer, owner solana.PublicKey, accounts []Account, blockhash solana.Hash) (string, error) {
	if payer.IsZero() || owner.IsZero() || payer == owner || blockhash == (solana.Hash{}) ||
		len(accounts) == 0 || len(accounts) > BatchSize {
		return "", errors.New("invalid wallet setup batch")
	}
	instructions := make([]solana.Instruction, 0, len(accounts))
	for i, account := range accounts {
		mint := account.Mint.String()
		xstock := solana_balance.IsXStockMint(mint) || (account.setupOnly && setupOnlySymbols[mint] != "")
		if !((mint == jupiter_autotrade.USDCMint && account.Program == solana.TokenProgramID) ||
			(xstock && account.Program == solana.Token2022ProgramID)) ||
			slices.Contains(accounts[:i], account) {
			return "", errors.New("invalid mint or token program in wallet setup batch")
		}
		instruction, err := ata.NewCreateIdempotentInstructionWithTokenProgram(payer, owner, account.Mint, account.Program).ValidateAndBuild()
		if err != nil {
			return "", err
		}
		instructions = append(instructions, instruction)
	}
	tx, err := solana.NewTransaction(instructions, blockhash, solana.TransactionPayer(payer))
	if err != nil {
		return "", err
	}
	tx.Signatures = make([]solana.Signature, 1)
	return tx.ToBase64()
}
