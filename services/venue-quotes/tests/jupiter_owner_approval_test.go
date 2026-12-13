package tests

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"tradingbot/venue-quotes/internal/jupiter_signing"
)

func TestJupiterOwnerApproval(t *testing.T) {
	binary := buildCommand(t, "jupiter-owner-approval")
	for _, version := range []string{"3", "4", "5"} {
		t.Run("version_"+version, func(t *testing.T) {
			checkJupiterOwnerApproval(t, binary, version)
		})
	}
}

func checkJupiterOwnerApproval(t *testing.T, binary, version string) {
	t.Helper()
	authority, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(private)
	authorityAddress := solana.PublicKeyFromBytes(authority).String()
	tradingAddress := solana.NewWallet().PublicKey().String()
	buy := strings.Repeat("a", 64)
	sell := strings.Repeat("b", 64)
	limit := func(hash string) jupiter_signing.RouteLimits {
		return jupiter_signing.RouteLimits{ProfileSHA256: hash, MaximumInputAmount: "18446744073709551615",
			MinimumOutputNumerator: "90", MinimumOutputDenominator: "100", MaximumFeeLamports: "5000", MaximumSlippageBPS: 50}
	}
	policy := jupiter_signing.OwnerPolicyDocument{SchemaVersion: version, Owner: tradingAddress,
		ExpiresAt: time.Now().UTC().Add(time.Hour), Routes: []jupiter_signing.RouteLimits{limit(buy), limit(sell)}, AllowAutomation: true,
		AutomationBudget: &jupiter_signing.AutomationBudget{
			MaximumTrades: 2, MaximumInputAmountByMint: map[string]string{usdcMint: "1000000", nvdaMint: "10000"}, MaximumTotalFeeLamports: "11000",
		}}
	tradeCount := "До 2"
	if version == "4" {
		policy.AutomationBudget.MaximumTrades = 0
		policy.AutomationBudget.UnlimitedTrades = true
		tradeCount = "Без лимита"
	} else if version == "5" {
		policy.AutomationBudget = nil
		for i := range policy.Routes {
			policy.Routes[i].MaximumInputAmount = ""
		}
	}
	canonical, err := json.Marshal(policy)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.json")
	output := filepath.Join(dir, "authority.signature")
	args := []string{"-policy", path, "-authority", authorityAddress, "-signature", output, "-buy-profile", buy, "-sell-profile", sell}
	if err := os.WriteFile(path, append(append([]byte{}, canonical...), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := runCommand(t, binary, nil, args...); err == nil || !strings.Contains(string(got), "not canonical") {
		t.Fatalf("noncanonical policy output = %s, error = %v", got, err)
	}
	if err := os.WriteFile(path, canonical, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := command(t, ctx, binary, nil, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	t.Cleanup(func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	})
	scanner := bufio.NewScanner(stdout)
	var startup struct {
		URL             string `json:"url"`
		AuthorityBase64 string `json:"authority_base64"`
	}
	if !scanner.Scan() || json.Unmarshal(scanner.Bytes(), &startup) != nil || !strings.HasPrefix(startup.URL, "http://127.0.0.1:") ||
		startup.AuthorityBase64 != base64.StdEncoding.EncodeToString(authority) {
		t.Fatalf("unexpected startup message: %q, error = %v", scanner.Text(), scanner.Err())
	}
	client := &http.Client{Timeout: 4 * time.Second}
	request := func(method, path, host, origin, content string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, startup.URL+path, strings.NewReader(content))
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			req.Host = host
		}
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		if method == http.MethodPost {
			req.Header.Set("Content-Type", "text/plain")
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(body)
	}
	wire := jupiter_signing.OwnerPolicyMessage(canonical)
	status, page := request(http.MethodGet, "", "", "", "")
	if status != http.StatusOK || !strings.Contains(page, tradingAddress) ||
		!strings.Contains(page, "BUY") || !strings.Contains(page, "SELL") || !strings.Contains(page, base64.StdEncoding.EncodeToString(wire)) {
		t.Fatalf("policy review did not display the required values, HTTP %d", status)
	}
	if version == "5" {
		if !strings.Contains(page, "В пределах доступного баланса кошелька") || !strings.Contains(page, "Подпись разрешает TradingBot совершать сделки") ||
			strings.Contains(page, "Бюджет на весь срок политики") {
			t.Fatal("wallet-funded policy did not display the automatic spending authorization")
		}
	} else if !strings.Contains(page, "<dd>"+tradeCount+"</dd>") || !strings.Contains(page, "11000 лампортов") ||
		!strings.Contains(page, "1000000 в минимальных единицах токена") || !strings.Contains(page, "18446744073709551615 в минимальных единицах токена") {
		t.Fatal("legacy policy did not display its exact limits")
	}
	encoded := base64.StdEncoding.EncodeToString(ed25519.Sign(private, wire))
	wrong := base64.StdEncoding.EncodeToString(ed25519.Sign(private, canonical))
	origin := strings.TrimSuffix(startup.URL, "/")
	for _, variant := range []struct {
		name, host, origin, body string
		status                   int
	}{
		{"wrong host", "attacker.invalid", origin, encoded, http.StatusBadRequest},
		{"missing origin", "", "", encoded, http.StatusForbidden},
		{"wrong origin", "", "https://attacker.invalid", encoded, http.StatusForbidden},
		{"overlarge request", "", origin, encoded + "x", http.StatusBadRequest},
		{"wrong signing domain", "", origin, wrong, http.StatusUnprocessableEntity},
	} {
		if got, response := request(http.MethodPost, "signature", variant.host, variant.origin, variant.body); got != variant.status {
			t.Fatalf("%s: status = %d, response = %q", variant.name, got, response)
		}
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected requests created an output file: %v", err)
	}
	if err := os.WriteFile(output, []byte("previous signature"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := request(http.MethodPost, "signature", "", origin, encoded); got != http.StatusConflict {
		t.Fatalf("expected existing output conflict, got %d", got)
	}
	if got, err := os.ReadFile(output); err != nil || string(got) != "previous signature" {
		t.Fatalf("existing output changed, error = %v", err)
	}
	if err := os.Remove(output); err != nil {
		t.Fatal(err)
	}
	if got, response := request(http.MethodPost, "signature", "", origin, encoded); got != http.StatusNoContent {
		t.Fatalf("valid signature: status = %d, response = %q", got, response)
	}
	if !scanner.Scan() || scanner.Text() != `{"status":"signature_saved"}` {
		t.Fatalf("receipt = %q, error = %v", scanner.Text(), scanner.Err())
	}
	if err := cmd.Wait(); err != nil {
		waited = true
		t.Fatal(err)
	}
	waited = true
	if got, err := os.ReadFile(output); err != nil || string(got) != encoded {
		t.Fatalf("detached signature did not persist unchanged, error = %v", err)
	}
}
