package tests

import (
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	"tradingbot/short-execution/internal/hyperliquid"
	"tradingbot/short-execution/internal/hyperliquid_signing"
)

const (
	sdkFixtureNonce  = 1760000000000
	sdkFixtureExpiry = 1760000015000
	sdkFixtureAgent  = "0x7E5F4552091A69125d5DfCb7b8C2659029395Bdf"
)

// These vectors came from the official hyperliquid-python-sdk 0.24.1 and
// eth_account's EIP-712 encoder. The expired nonce and public fixture key (1)
// cannot be used to authorize a live order.
func TestHyperliquidSigningSDKParity(t *testing.T) {
	for _, tc := range []struct {
		name      string
		buy       bool
		price     string
		digest    string
		signature hyperliquid.Signature
	}{
		{
			name: "open_short", price: "149.89", digest: "2a92b761624944e17bfdf7c6f182f8401809b521b3ff45ca818b9ec49ae9f352",
			signature: hyperliquid.Signature{
				R: "0xe0447f62ba2c9374ec25a7dafdf7ced1f70be6911597da78560161565fedb97b",
				S: "0xffb0fe3cc4b1816e8f4d22c1e9ef74f304c4a36fd66e38fa49d67d9e37c1357", V: 27,
			},
		},
		{
			name: "reduce_only_cover", buy: true, price: "149.9",
			digest: "3b84f5df939eb84f03de0aaa624e4c7b8a0a1be9af434ce1d605a72f4b301c29",
			signature: hyperliquid.Signature{
				R: "0x8f06f15ba590cf0f921a30661e8e50fc199b498396c80e06150613e25f7d7f7a",
				S: "0x5fda259cd2f642d9ca1e759199c42ecd247d6a4ff1488bc5c12949c385826f7f", V: 28,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := sdkOrderFixture(tc.buy, tc.price)
			digest, err := hyperliquid_signing.Digest(action, sdkFixtureNonce, sdkFixtureExpiry)
			if err != nil || hex.EncodeToString(digest[:]) != tc.digest {
				t.Fatalf("digest = %x (%v), want %s", digest, err, tc.digest)
			}
			if err := hyperliquid_signing.Verify(digest, tc.signature, sdkFixtureAgent); err != nil {
				t.Fatalf("did not verify official SDK signature: %v", err)
			}
			var publicFixture [32]byte
			publicFixture[31] = 1
			signed, err := hyperliquid_signing.Sign(digest, publicFixture)
			if err != nil || signed != tc.signature {
				t.Fatalf("signature = %+v (%v), want %+v", signed, err, tc.signature)
			}

			changed, err := hyperliquid_signing.Digest(action, sdkFixtureNonce, sdkFixtureExpiry+1)
			if err != nil || hyperliquid_signing.Verify(changed, tc.signature, sdkFixtureAgent) == nil {
				t.Fatal("original signature accepted a different expiry")
			}
			if hyperliquid_signing.Verify(digest, tc.signature, "0x"+strings.Repeat("1", 40)) == nil {
				t.Fatal("signature accepted for another API wallet")
			}

			// Flipping recovery and S would still recover the same signer if
			// the verification accepted the noncanonical ECDSA equivalent.
			order, _ := new(big.Int).SetString("fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141", 16)
			s, _ := new(big.Int).SetString(tc.signature.S[2:], 16)
			malleated := tc.signature
			malleated.S = "0x" + order.Sub(order, s).Text(16)
			malleated.V = 55 - malleated.V
			if hyperliquid_signing.Verify(digest, malleated, sdkFixtureAgent) == nil {
				t.Fatal("noncanonical high-S signature accepted")
			}
		})
	}
}

func TestHyperliquidSigningRejectsUnsafeAction(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(action *hyperliquid.OrderAction)
	}{
		{"buy_without_reduce_only", func(a *hyperliquid.OrderAction) { a.Orders[0].IsBuy = true }},
		{"resting_order", func(a *hyperliquid.OrderAction) { a.Orders[0].Type.Limit.TIF = "Gtc" }},
		{"multi_order", func(a *hyperliquid.OrderAction) { a.Orders = append(a.Orders, a.Orders[0]) }},
		{"leverage_action", func(a *hyperliquid.OrderAction) { a.Type = "updateLeverage" }},
		{"other_group", func(a *hyperliquid.OrderAction) { a.Grouping = "normalTpsl" }},
		{"ambiguous_amount", func(a *hyperliquid.OrderAction) { a.Orders[0].Size = "3.3370" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := sdkOrderFixture(false, "149.89")
			tc.change(&action)
			if _, err := hyperliquid_signing.Digest(action, sdkFixtureNonce, sdkFixtureExpiry); err == nil {
				t.Fatal("action outside the short signer scope was accepted")
			}
		})
	}
	if _, err := hyperliquid_signing.Digest(sdkOrderFixture(false, "149.89"), sdkFixtureNonce, 0); err == nil {
		t.Fatal("absent expiry was accepted")
	}
}

func sdkOrderFixture(buy bool, price string) hyperliquid.OrderAction {
	return hyperliquid.OrderAction{Type: "order", Grouping: "na", Orders: []hyperliquid.OrderRequest{
		{Asset: 110002, IsBuy: buy, Price: price, Size: "3.337", ReduceOnly: buy,
			Type: hyperliquid.OrderType{Limit: hyperliquid.LimitOrderType{TIF: "Ioc"}}},
	}}
}
