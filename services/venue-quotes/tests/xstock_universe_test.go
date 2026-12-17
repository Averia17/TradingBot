package tests

import (
	"errors"
	"strings"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestXStockSettlementPair(t *testing.T) {
	const apple = "XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp"
	const abbvie = "XswbinNKyPmzTa5CskMbCPvMW6G5CMnZXZEeQSSQoie"

	for _, test := range []struct {
		name        string
		input       string
		output      string
		inDecimals  uint8
		outDecimals uint8
		valid       bool
	}{
		{"buy", usdcMint, apple, 6, 8, true},
		{"sell", apple, usdcMint, 8, 6, true},
		{"excluded_mint", usdcMint, abbvie, 6, 8, false},
		{"wrong_decimals", apple, usdcMint, 6, 6, false},
		{"wrong_quote_asset", apple, usdtMint, 8, 6, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			expect := solana_balance.SettlementExpectation{
				SignedTransactionSHA256: strings.Repeat("1", 64),
				InputAccount:            usdcVault, OutputAccount: usdtVault,
				InputMint: test.input, InputDecimals: test.inDecimals,
				OutputMint: test.output, OutputDecimals: test.outDecimals,
				InputAmount: "100000000", MinimumOutputAmount: "100000", MaximumFeeLamports: "1000000",
				LoadedAddresses: &solana_balance.SettlementLoadedAddresses{
					Writable: []string{raydiumPool}, Readonly: []string{raydiumConfig},
				},
			}
			if expect.Valid() != test.valid {
				t.Fatalf("unexpected validity for %s → %s", test.input, test.output)
			}
		})
	}
}

func TestXStockIssuerIdentity(t *testing.T) {
	tests := []struct {
		name   string
		symbol string
		mint   string
		valid  bool
	}{
		{"apple", "AAPLx", "XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp", true},
		{"berkshire", "BRK.Bx", "Xs6B6zawENwAbWVi7w92rjazLuAr5Az59qgWKcNb45x", true},
		{"asml", "ASMLx", "XshuHQ6o6SVpUNawvnnTMxsZ4tacZsNgVCLorv7TkFq", true},
		{"tsm", "TSMx", "XsafvsGtzFqqHgTnA3aPC83EAMkacU5mcGtcSayhpVV", true},
		{"registry_only", "TESTx", "4vJ9JU1bJJE96FWSJKvHsmmFADCg4gpZQff4P3bkLKi", true},
		{"abbvie_excluded", "ABBVx", "XswbinNKyPmzTa5CskMbCPvMW6G5CMnZXZEeQSSQoie", false},
		{"ticker_mint_mismatch", "TSLAx", "XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp", false},
		{"unsupported_mint", "AAPLx", usdtMint, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			observation := solana_balance.XStockMintObservation{
				Symbol: test.symbol, Mint: test.mint, Decimals: 8, TokenProgram: solana.Token2022ProgramID.String(),
				Scale: solana_balance.XStockMintScale{EffectiveMultiplier: "1.25"},
			}
			normalized, err := observation.NormalizeAmount("200000000")
			if test.valid {
				if err != nil || normalized != "2.5" {
					t.Fatalf("unexpected normalized amount %q: %v", normalized, err)
				}
			} else if !errors.Is(err, solana_balance.ErrUnsupportedXStockState) {
				t.Fatalf("unexpected identity result: %v", err)
			}
		})
	}
}
