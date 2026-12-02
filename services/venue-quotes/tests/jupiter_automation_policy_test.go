package tests

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_signing"
)

func TestSignerCommand_UnsafeBackendsDisabled(t *testing.T) {
	binary := buildCommand(t, "jupiter-signer")
	seed := base64.StdEncoding.EncodeToString(make([]byte, ed25519.SeedSize))
	for _, option := range []struct{ arg, message string }{
		{"--sign", "environment-based wallet signing is disabled"},
		{"--check", "environment-based wallet signing is disabled"},
		{"--sign-kms-auto", "KMS automation requires a signer-owned durable budget and is disabled"},
	} {
		t.Run(option.arg, func(t *testing.T) {
			output, err := runCommand(t, binary, []string{jupiter_signing.WalletSeedEnv + "=" + seed}, option.arg)
			if err == nil || !strings.Contains(string(output), option.message) || strings.Contains(string(output), seed) {
				t.Fatal("disabled signer mode did not reject safely")
			}
		})
	}
}

func TestJupiterAutomationPolicy(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	mintBudget := func(amount string) *jupiter_signing.AutomationBudget {
		return &jupiter_signing.AutomationBudget{
			MaximumTrades: 1, MaximumInputAmountByMint: map[string]string{usdcMint: amount, nvdaMint: "2"},
			MaximumTotalFeeLamports: "10000",
		}
	}
	now := time.Now().UTC()
	for _, scenario := range []struct {
		name, version string
		automatic     bool
		budget        *jupiter_signing.AutomationBudget
		valid, allows bool
	}{
		{"manual_v1", "1", false, nil, true, false},
		{"unbudgeted_v2", "2", true, nil, true, false},
		{"missing_budget", "3", true, nil, false, false},
		{"invalid_mint_amount", "3", true, mintBudget("0"), false, false},
		{"budgeted_v3", "3", true, mintBudget("10"), true, true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			document := jupiter_signing.OwnerPolicyDocument{
				Owner: usdcMint, ExpiresAt: now.Add(time.Hour), SchemaVersion: scenario.version,
				AllowAutomation: scenario.automatic, AutomationBudget: scenario.budget,
				Routes: []jupiter_signing.RouteLimits{{
					ProfileSHA256: strings.Repeat("1", 64), MaximumInputAmount: "1", MinimumOutputNumerator: "1",
					MinimumOutputDenominator: "1", MaximumFeeLamports: "5000", MaximumSlippageBPS: 10,
				}},
			}
			wire, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			signature := ed25519.Sign(private, jupiter_signing.OwnerPolicyMessage(wire))
			policy, err := jupiter_signing.VerifyOwnerPolicy(wire, signature, public, now)
			if (err == nil) != scenario.valid || policy.AllowsAutomation() != scenario.allows {
				t.Fatalf("verification err=%v allows=%t", err, policy.AllowsAutomation())
			}
		})
	}
}
