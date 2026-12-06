package tests

import (
	"crypto/ed25519"
	"encoding/json"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestPhantomWalletCanAuthorizeOwnManualPolicy(t *testing.T) {
	public, wallet, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	_, approval, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	candidate := jupiter_signing.OwnerPolicyDocument{
		SchemaVersion: "1", Owner: solana.PublicKeyFromBytes(public).String(), ExpiresAt: now.Add(time.Hour),
		Routes: []jupiter_signing.RouteLimits{{ProfileSHA256: strings.Repeat("a", 64),
			MaximumInputAmount: "10000000", MinimumOutputNumerator: "1", MinimumOutputDenominator: "1",
			MaximumFeeLamports: "1000000", MaximumSlippageBPS: 10}},
	}
	for _, mode := range []string{"manual", "automated"} {
		t.Run(mode, func(t *testing.T) {
			document := candidate
			if mode == "automated" {
				document.SchemaVersion = "3"
				document.AllowAutomation = true
				document.AutomationBudget = &jupiter_signing.AutomationBudget{MaximumTrades: 1,
					MaximumInputAmountByMint: map[string]string{usdcMint: "10000000"}, MaximumTotalFeeLamports: "1000000"}
			}
			wire, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			signature := ed25519.Sign(wallet, jupiter_signing.OwnerPolicyMessage(wire))
			policy, err := jupiter_signing.VerifyOwnerPolicy(wire, signature, public, now)
			if err != nil {
				t.Fatal(err)
			}
			_, err = jupiter_signing.NewWithExternalWallet(&solana_balance.Client{}, &jupiter_signing.PostgresReservations{}, testKey(approval), policy)
			if (err != nil) != (mode == "automated") {
				t.Fatalf("unexpected wallet policy result: %v", err)
			}
		})
	}
}
