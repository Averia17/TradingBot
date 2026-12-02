package tests

import (
	"encoding/hex"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/phoenix_verify"
)

func TestPhoenixVerifyIOC(t *testing.T) {
	for _, action := range []string{execution.OpenShort, execution.CloseShort} {
		t.Run(action, func(t *testing.T) {
			instruction, market, order := phoenixIOCFixture(t, action)
			verified, err := phoenix_verify.Verify([]phoenix_verify.Instruction{instruction}, market, order)
			if err != nil {
				t.Fatal(err)
			}
			data, err := verified.Data()
			if err != nil || len(data) != 65 || verified.ProgramID().String() != phoenix_verify.MainnetProgramID ||
				len(verified.Accounts()) != len(instruction.Keys) {
				t.Fatalf("invalid verified order: %v", err)
			}
			for i, value := range instruction.Data {
				if uint16(data[i]) != value {
					t.Fatalf("unexpected packet byte at %d", i)
				}
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*phoenix_verify.Instruction, *phoenix_verify.MarketAccounts)
	}{
		{"wrong_program", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.ProgramID = solana.SystemProgramID.String()
		}},
		{"cross_margin", func(_ *phoenix_verify.Instruction, market *phoenix_verify.MarketAccounts) {
			market.SubaccountIndex = 0
		}},
		{"authority_is_writable", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Keys[3].IsWritable = true
		}},
		{"different_isolated_trader", func(ix *phoenix_verify.Instruction, market *phoenix_verify.MarketAccounts) {
			ix.Keys[4].Pubkey = market.PerpAssetMap
			market.TraderAccount = market.PerpAssetMap
		}},
		{"different_book", func(ix *phoenix_verify.Instruction, market *phoenix_verify.MarketAccounts) {
			ix.Keys[len(ix.Keys)-2].Pubkey = market.SplineCollection
		}},
		{"second_market_signer", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Keys[len(ix.Keys)-2].IsSigner = true
		}},
		{"different_price_bound", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Data[11]++
		}},
		{"different_base_size", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Data[19]++
		}},
		{"unbounded_quote_size", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Data[27] = 1
		}},
		{"permits_partial_fill", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Data[28]--
		}},
		{"unsafe_self_trade_behavior", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Data[44] = 1
		}},
		{"different_client_id", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Data[46] = 1
		}},
		{"cover_not_reduce_only", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Data[63] = 0
		}},
		{"cancels_existing_orders", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Data[64] = 1
		}},
		{"unexpected_trailing_byte", func(ix *phoenix_verify.Instruction, _ *phoenix_verify.MarketAccounts) {
			ix.Data = append(ix.Data, 1)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instruction, market, order := phoenixIOCFixture(t, execution.CloseShort)
			tc.change(&instruction, &market)
			if verified, err := phoenix_verify.Verify([]phoenix_verify.Instruction{instruction}, market, order); err == nil || verified != nil {
				t.Fatal("instruction outside the approved profile was accepted")
			}
		})
	}
	t.Run("additional_collateral_action", func(t *testing.T) {
		instruction, market, order := phoenixIOCFixture(t, execution.OpenShort)
		transfer := phoenix_verify.Instruction{ProgramID: solana.SystemProgramID.String()}
		if verified, err := phoenix_verify.Verify([]phoenix_verify.Instruction{instruction, transfer}, market, order); err == nil ||
			verified != nil {
			t.Fatal("extra instruction was accepted")
		}
	})
}

func phoenixIOCFixture(t *testing.T, action string) (phoenix_verify.Instruction, phoenix_verify.MarketAccounts, phoenix_verify.Order) {
	t.Helper()
	market := phoenix_verify.MarketAccounts{
		Authority: solana.NewWallet().PublicKey().String(), TraderPDAIndex: 2, SubaccountIndex: 1,
		PerpAssetMap: syntheticAddress(1), Orderbook: syntheticAddress(2), SplineCollection: syntheticAddress(3),
		GlobalTraderIndex: []string{syntheticAddress(4)}, ActiveTraderBuffer: []string{syntheticAddress(5)},
	}
	var err error
	market.TraderAccount, err = phoenix_verify.DeriveTraderAccount(market.Authority, market.TraderPDAIndex, market.SubaccountIndex)
	if err != nil {
		t.Fatal(err)
	}
	instruction := phoenix_verify.Instruction{ProgramID: phoenix_verify.MainnetProgramID, Keys: []phoenix_verify.AccountMeta{
		{Pubkey: phoenix_verify.MainnetProgramID},
		{Pubkey: "GdxfTLSsdSY37G6fZoYtdGDSfgFnbT2EmRpuePZxWShS"},
		{Pubkey: "2zskx2iyCvb6Stg7RBZkt1f6MrF4dpYtMG3yMvKwqtUZ", IsWritable: true},
		{Pubkey: market.Authority, IsSigner: true},
		{Pubkey: market.TraderAccount, IsWritable: true},
		{Pubkey: market.PerpAssetMap, IsWritable: true},
		{Pubkey: market.GlobalTraderIndex[0], IsWritable: true},
		{Pubkey: market.ActiveTraderBuffer[0], IsWritable: true},
		{Pubkey: market.Orderbook, IsWritable: true},
		{Pubkey: market.SplineCollection, IsWritable: true},
	}}
	// Pins the SDK discriminator and the Borsh IOC with 15292 ticks and
	// an exact 7000-lot fill. Bid-to-cover changes side and reduce-only.
	const ask = "5a76c0fcc0632791" + "020101" +
		"bc3b000000000000" + "581b000000000000" + "00" +
		"581b000000000000" + "0000000000000000" + "0000" +
		"00000000000000000000000000000000" + "000000"
	data, err := hex.DecodeString(ask)
	if err != nil || len(data) != 65 {
		t.Fatalf("invalid test vector length %d: %v", len(data), err)
	}
	if action == execution.CloseShort {
		data[9], data[63] = 0, 128
	}
	instruction.Data = make([]uint16, len(data))
	for i, value := range data {
		instruction.Data[i] = uint16(value)
	}
	return instruction, market, phoenix_verify.Order{Action: action, BaseLots: 7000, PriceTicks: 15292}
}

func syntheticAddress(id byte) string {
	var key solana.PublicKey
	key[0] = id
	return key.String()
}
