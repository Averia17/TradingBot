package jupiter_signing

import (
	"crypto/ed25519"
	"encoding/json"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_verify"
)

func TestOwnerPolicyBindsRouteAndExactRawRiskLimits(t *testing.T) {
	now := time.Now().UTC()
	owner := solana.PublicKeyFromBytes(testKey(t).PublicKey()).String()
	route := jupiter_verify.RoutePolicy{
		Owner: owner, InputMint: "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v",
		OutputMint: "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB", InputDecimals: 6, OutputDecimals: 6,
		AccountKeys:         []string{owner, "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"},
		InstructionAccounts: []uint16{0, 1}, ReadonlyUnsignedAccounts: 1,
		InputAmount: "100", MinimumOutputAmount: "90", MaximumFeeLamports: "5000",
		MaximumSlippageBPS: 50, ExpiresAt: now.Add(time.Second),
	}
	profile, err := RouteProfileSHA256(route)
	if err != nil {
		t.Fatal(err)
	}
	doc := OwnerPolicyDocument{
		SchemaVersion: "1", Owner: owner, ExpiresAt: now.Add(time.Minute),
		Routes: []RouteLimits{{
			ProfileSHA256: profile, MaximumInputAmount: "100", MinimumOutputNumerator: "9", MinimumOutputDenominator: "10",
			MaximumFeeLamports: "5000", MaximumSlippageBPS: 50,
		}},
	}
	wire, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	authority := testKey(t)
	signature := ed25519.Sign(authority.secret, OwnerPolicyMessage(wire))
	policy, err := VerifyOwnerPolicy(wire, signature, authority.PublicKey(), now)
	if err != nil || len(policy.SHA256()) != 64 || !policy.allows(route, now) {
		t.Fatalf("valid policy refused: %v", err)
	}
	for _, invalid := range []struct {
		name   string
		change func(*jupiter_verify.RoutePolicy)
	}{
		{"input cap", func(r *jupiter_verify.RoutePolicy) { r.InputAmount = "101" }},
		{"output floor", func(r *jupiter_verify.RoutePolicy) { r.MinimumOutputAmount = "89" }},
		{"fee cap", func(r *jupiter_verify.RoutePolicy) { r.MaximumFeeLamports = "5001" }},
		{"slippage cap", func(r *jupiter_verify.RoutePolicy) { r.MaximumSlippageBPS = 51 }},
		{"other mint", func(r *jupiter_verify.RoutePolicy) { r.OutputMint = r.InputMint }},
		{"other account order", func(r *jupiter_verify.RoutePolicy) { r.AccountKeys = []string{r.AccountKeys[1], r.AccountKeys[0]} }},
		{"late route", func(r *jupiter_verify.RoutePolicy) { r.ExpiresAt = doc.ExpiresAt.Add(time.Second) }},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			changed := route
			invalid.change(&changed)
			if policy.allows(changed, now) {
				t.Fatal("account-writer route exceeded the signed owner limits")
			}
		})
	}
	if _, err := VerifyOwnerPolicy(wire, signature, testKey(t).PublicKey(), now); err == nil {
		t.Fatal("signature accepted from an unpinned policy key")
	}
	if _, err := VerifyOwnerPolicy(wire, signature, authority.PublicKey(), doc.ExpiresAt); err == nil {
		t.Fatal("expired owner policy accepted")
	}
	ambiguous := append(append([]byte(nil), wire[:len(wire)-1]...), []byte(`,"schema_version":"1"}`)...)
	if _, err := VerifyOwnerPolicy(ambiguous, ed25519.Sign(authority.secret, OwnerPolicyMessage(ambiguous)), authority.PublicKey(), now); err == nil {
		t.Fatal("ambiguous owner policy accepted")
	}
}
