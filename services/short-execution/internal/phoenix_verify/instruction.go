// Package phoenix_verify checks one direct Phoenix perpetual IOC instruction.
package phoenix_verify

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/short-execution/internal/execution"
)

// MainnetProgramID is the Rise Phoenix perpetuals program, as pinned in
// Ellipsis-Labs/rise-public commit 930d60041906c64eb388d74dfdccb1fe70138db6.
const MainnetProgramID = "EtrnLzgbS7nMMy5fbD42kXiUzGg8XQzJ972Xtk1cjWih"

const (
	logAuthority        = "GdxfTLSsdSY37G6fZoYtdGDSfgFnbT2EmRpuePZxWShS"
	globalConfiguration = "2zskx2iyCvb6Stg7RBZkt1f6MrF4dpYtMG3yMvKwqtUZ"
)

var program = solana.MustPublicKeyFromBase58(MainnetProgramID)

type AccountMeta struct {
	Pubkey     string `json:"pubkey"`
	IsSigner   bool   `json:"isSigner"`
	IsWritable bool   `json:"isWritable"`
}

type Instruction struct {
	ProgramID string        `json:"programId"`
	Keys      []AccountMeta `json:"keys"`
	Data      []uint16      `json:"data"`
}

// MarketAccounts comes from independently pinned policy and market state.
type MarketAccounts struct {
	Authority          string   `json:"authority"`
	TraderAccount      string   `json:"trader_account"`
	TraderPDAIndex     uint8    `json:"trader_pda_index"`
	SubaccountIndex    uint8    `json:"subaccount_index"`
	PerpAssetMap       string   `json:"perp_asset_map"`
	Orderbook          string   `json:"orderbook"`
	SplineCollection   string   `json:"spline_collection"`
	GlobalTraderIndex  []string `json:"global_trader_index"`
	ActiveTraderBuffer []string `json:"active_trader_buffer"`
}

type Order struct {
	Action     string
	BaseLots   uint64
	PriceTicks uint64
}

// DeriveTraderAccount derives the official Phoenix isolated subaccount PDA.
func DeriveTraderAccount(authority string, pdaIndex, subaccountIndex uint8) (string, error) {
	owner, err := solana.PublicKeyFromBase58(authority)
	if err != nil || owner.IsZero() || !owner.IsOnCurve() || subaccountIndex == 0 {
		return "", errors.New("invalid Phoenix isolated trader authority")
	}
	trader, _, err := solana.FindProgramAddress([][]byte{
		[]byte("trader"), owner[:], {pdaIndex, subaccountIndex},
	}, program)
	if err != nil {
		return "", errors.New("derive Phoenix isolated trader account")
	}
	return trader.String(), nil
}

// Verify rebuilds the exact allowed packet and account list. Its result has
// no transfer, account setup, delegate, or additional instruction.
func Verify(instructions []Instruction, market MarketAccounts, expected Order) (solana.Instruction, error) {
	if len(instructions) != 1 || instructions[0].ProgramID != MainnetProgramID {
		return nil, errors.New("expected one direct Phoenix market-order instruction")
	}
	data, err := expectedIOC(expected)
	if err != nil {
		return nil, err
	}
	received := instructions[0].Data
	if len(received) != len(data) {
		return nil, errors.New("unexpected Phoenix market-order packet length")
	}
	actual := make([]byte, len(data))
	for i, value := range received {
		if value > math.MaxUint8 {
			return nil, errors.New("invalid Phoenix instruction byte")
		}
		actual[i] = byte(value)
	}
	if !bytes.Equal(actual, data) {
		return nil, errors.New("Phoenix instruction differs from the approved IOC order")
	}
	accounts, err := verifiedAccounts(instructions[0].Keys, market)
	if err != nil {
		return nil, err
	}
	return solana.NewInstruction(program, accounts, data), nil
}

func verifiedAccounts(received []AccountMeta, market MarketAccounts) ([]*solana.AccountMeta, error) {
	trader, err := DeriveTraderAccount(market.Authority, market.TraderPDAIndex, market.SubaccountIndex)
	if err != nil || trader != market.TraderAccount {
		return nil, errors.New("Phoenix policy trader does not match the isolated owner PDA")
	}
	if len(market.GlobalTraderIndex) == 0 || len(market.ActiveTraderBuffer) == 0 ||
		len(received) > math.MaxUint8 ||
		len(received) != 8+len(market.GlobalTraderIndex)+len(market.ActiveTraderBuffer) {
		return nil, errors.New("unexpected Phoenix market-order account count")
	}
	// Account groups are initialized exactly as the pinned Rise market_order.rs
	// builder supplies them. The trader authority here is a read-only signer.
	wanted := []AccountMeta{
		{Pubkey: MainnetProgramID},
		{Pubkey: logAuthority},
		{Pubkey: globalConfiguration, IsWritable: true},
		{Pubkey: market.Authority, IsSigner: true},
		{Pubkey: trader, IsWritable: true},
		{Pubkey: market.PerpAssetMap, IsWritable: true},
	}
	for _, accounts := range [][]string{market.GlobalTraderIndex, market.ActiveTraderBuffer} {
		for _, address := range accounts {
			wanted = append(wanted, AccountMeta{Pubkey: address, IsWritable: true})
		}
	}
	wanted = append(wanted,
		AccountMeta{Pubkey: market.Orderbook, IsWritable: true},
		AccountMeta{Pubkey: market.SplineCollection, IsWritable: true},
	)
	accounts := make([]*solana.AccountMeta, 0, len(wanted))
	seen := make(map[solana.PublicKey]bool, len(wanted))
	for i, meta := range wanted {
		if received[i] != meta {
			return nil, errors.New("Phoenix instruction account does not match the approved market and flags")
		}
		key, err := solana.PublicKeyFromBase58(meta.Pubkey)
		if err != nil || key.IsZero() || seen[key] {
			return nil, errors.New("invalid or duplicate Phoenix account address")
		}
		seen[key] = true
		accounts = append(accounts, &solana.AccountMeta{
			PublicKey: key, IsSigner: meta.IsSigner, IsWritable: meta.IsWritable,
		})
	}
	return accounts, nil
}

func expectedIOC(order Order) ([]byte, error) {
	if order.BaseLots == 0 || order.BaseLots > math.MaxInt64 ||
		order.PriceTicks == 0 || order.PriceTicks > math.MaxInt64 {
		return nil, errors.New("invalid approved market-order size or price")
	}
	var side, flags byte
	switch order.Action {
	case execution.OpenShort:
		side = 1 // Ask
	case execution.CloseShort:
		flags = 128 // Bid, reduce only
	default:
		return nil, errors.New("invalid Phoenix short action")
	}
	// Exact Borsh layout from the pinned Rise order_packet.rs. A price bound
	// and full base-lot fill are required. The HTTP builder has no client ID
	// or expiry-slot input. The verified transaction uses a fresh blockhash.
	discriminator := sha256.Sum256([]byte("global:place_market_order"))
	data := append(make([]byte, 0, 65), discriminator[:8]...)
	data = append(data, 2, side, 1) // ImmediateOrCancel, side, Some(price)
	data = binary.LittleEndian.AppendUint64(data, order.PriceTicks)
	data = binary.LittleEndian.AppendUint64(data, order.BaseLots)
	data = append(data, 0) // No quote-lot size.
	data = binary.LittleEndian.AppendUint64(data, order.BaseLots)
	data = binary.LittleEndian.AppendUint64(data, 0) // No minimum quote lots.
	data = append(data, 0, 0)                        // Abort self trades and no match limit.
	data = append(data, make([]byte, 16)...)         // Zero client order ID.
	data = append(data, 0, flags, 0)                 // No expiry slot and no cancel-existing.
	return data, nil
}
