package tests

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
)

func TestSignerCommand_UnsafeBackendsDisabled(t *testing.T) {
	binary := buildCommand(t, "jupiter-signer")
	seed := base64.StdEncoding.EncodeToString(make([]byte, ed25519.SeedSize))
	for _, option := range []struct{ arg, message string }{
		{"--sign", "environment-based wallet signing is disabled"},
		{"--check", "environment-based wallet signing is disabled"},
		{"--sign-kms-auto", "AWS KMS automation is disabled"},
		{"--sign-cdp-auto", "CDP signer requires an exclusive remote key configuration"},
	} {
		t.Run(option.arg, func(t *testing.T) {
			output, err := runCommand(t, binary, []string{jupiter_signing.WalletSeedEnv + "=" + seed}, option.arg)
			if err == nil || !strings.Contains(string(output), option.message) || strings.Contains(string(output), seed) {
				t.Fatal("disabled signer mode did not reject safely")
			}
		})
	}
}

func TestJupiterAutomationPolicy_UsesReservedWalletFunds(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	route := jupiter_verify.RoutePolicy{Owner: usdcMint, InputMint: usdcMint, OutputMint: nvdaMint,
		ExpiresAt: now.Add(time.Minute), MaximumFeeLamports: "5000", MaximumSlippageBPS: 10}
	profile, err := jupiter_signing.RouteProfileSHA256(route)
	if err != nil {
		t.Fatal(err)
	}
	doc := jupiter_signing.OwnerPolicyDocument{SchemaVersion: "5", Owner: usdcMint,
		ExpiresAt: now.Add(time.Hour), AllowAutomation: true, Routes: []jupiter_signing.RouteLimits{{
			ProfileSHA256: profile, MinimumOutputNumerator: "1", MinimumOutputDenominator: "2",
			MaximumFeeLamports: "5000", MaximumSlippageBPS: 10,
		}}}
	verify := func(document jupiter_signing.OwnerPolicyDocument) (jupiter_signing.OwnerPolicy, error) {
		t.Helper()
		wire, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		return jupiter_signing.VerifyOwnerPolicy(wire, ed25519.Sign(private, jupiter_signing.OwnerPolicyMessage(wire)), public, now)
	}
	policy, err := verify(doc)
	if err != nil || !policy.AllowsAutomationRoute(route) {
		t.Fatalf("wallet-funded policy rejected route: %v", err)
	}
	if floor, err := policy.MinimumOutputFor(route, "12000000001", now); err != nil || floor != "6000000001" {
		t.Fatalf("no exact output floor for reserved input: %q, %v", floor, err)
	}
	route.MaximumFeeLamports = "5001"
	if _, err := policy.MinimumOutputFor(route, "12000000001", now); err == nil {
		t.Fatal("accepted a fee above the owner's route terms")
	}
	doc.AllowAutomation = false
	if manual, err := verify(doc); err != nil || manual.AllowsAutomation() {
		t.Fatalf("expected wallet-funded limits without automatic signing: %v", err)
	}
	doc.Routes[0].MaximumInputAmount = "10000000"
	if _, err := verify(doc); err == nil {
		t.Fatal("accepted mixed wallet-funded and fixed input terms")
	}
}

func TestCDPSignerCommand_BudgetConfigurationRequired(t *testing.T) {
	binary := buildCommand(t, "jupiter-signer")
	output, err := runCommand(t, binary, nil, "--sign-cdp-auto")
	if err == nil || !strings.Contains(string(output), "missing signer budget database URL") {
		t.Fatal("CDP signer did not fail closed without its budget database")
	}
}

func TestJupiterAutomationPolicy_StockUniverseRoutes(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	document := jupiter_signing.OwnerPolicyDocument{
		SchemaVersion: "3", Owner: usdcMint, ExpiresAt: now.Add(time.Hour), AllowAutomation: true,
		AutomationBudget: &jupiter_signing.AutomationBudget{
			MaximumTrades: 2, MaximumInputAmountByMint: map[string]string{usdcMint: "100000000"},
			MaximumTotalFeeLamports: "2000000",
		},
	}
	for i := 1; i <= 46; i++ {
		document.Routes = append(document.Routes, jupiter_signing.RouteLimits{
			ProfileSHA256: fmt.Sprintf("%064x", i), MaximumInputAmount: "100000000",
			MinimumOutputNumerator: "1", MinimumOutputDenominator: "1",
			MaximumFeeLamports: "1000000", MaximumSlippageBPS: 10,
		})
	}
	wire, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	signature := ed25519.Sign(private, jupiter_signing.OwnerPolicyMessage(wire))
	policy, err := jupiter_signing.VerifyOwnerPolicy(wire, signature, public, now)
	if err != nil || !policy.AllowsAutomation() {
		t.Fatalf("signed policy at the route profile limit was rejected: %v", err)
	}
}

func TestJupiterAutomationPolicy_ThirtyAssetWalletRoutes(t *testing.T) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	doc := jupiter_signing.OwnerPolicyDocument{SchemaVersion: "5", Owner: usdcMint,
		ExpiresAt: now.Add(time.Hour), AllowAutomation: true}
	for i := 1; i <= 60; i++ {
		doc.Routes = append(doc.Routes, jupiter_signing.RouteLimits{
			ProfileSHA256: fmt.Sprintf("%064x", i), MinimumOutputNumerator: "18446744073709551615",
			MinimumOutputDenominator: "18446744073709551615", MaximumFeeLamports: "1000000", MaximumSlippageBPS: 10,
		})
	}
	wire, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	policy, err := jupiter_signing.VerifyOwnerPolicy(wire, ed25519.Sign(private, jupiter_signing.OwnerPolicyMessage(wire)), public, now)
	if err != nil || !policy.AllowsAutomation() {
		t.Fatalf("signed policy with BUY and SELL for 30 assets rejected: %v", err)
	}
	extra := doc.Routes[0]
	extra.ProfileSHA256 = fmt.Sprintf("%064x", 61)
	doc.Routes = append(doc.Routes, extra)
	if err := jupiter_signing.ValidateOwnerPolicyDocument(doc, now); err == nil {
		t.Fatal("accepted more routes than the portfolio supports")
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
	unlimited := mintBudget("10")
	unlimited.MaximumTrades = 0
	unlimited.UnlimitedTrades = true
	ambiguous := *unlimited
	ambiguous.MaximumTrades = 1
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
		{"unlimited_v3", "3", true, unlimited, false, false},
		{"unlimited_v4", "4", true, unlimited, true, true},
		{"ambiguous_v4", "4", true, &ambiguous, false, false},
		{"implicit_v4", "4", true, mintBudget("10"), false, false},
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
