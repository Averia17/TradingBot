package tests

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_signing"
)

func TestAdapterCommand_ConfigurationError(t *testing.T) {
	binary := buildCommand(t, "jupiter-adapter")
	t.Run("development_success", func(t *testing.T) {
		server := startAdapterCommand(t, binary)
		client := &http.Client{Timeout: 5 * time.Second}
		for _, route := range []struct {
			method, path, body string
			status             int
		}{
			{http.MethodGet, "/healthz", "", 204},
			{http.MethodPost, "/v1/quotes", quoteJSON, 503},
			{http.MethodGet, "/v1/price?mint=" + usdcMint, "", 503},
			{http.MethodGet, "/v1/balances", "", 503},
			{http.MethodPost, "/v1/swaps/prepare", "{}", 503},
			{http.MethodPost, "/v1/swaps/execute", "{}", 503},
		} {
			request, err := http.NewRequestWithContext(t.Context(), route.method, server+route.path, strings.NewReader(route.body))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Content-Type", "application/json")
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != route.status {
				t.Errorf("%s %s returned HTTP %d, want %d", route.method, route.path, response.StatusCode, route.status)
			}
		}
	})
	for _, tt := range []struct {
		name        string
		environment []string
		message     string
	}{
		{"wallet_seed", []string{jupiter_signing.WalletSeedEnv + "=synthetic-secret-marker"}, "belongs in the dedicated signer process"},
		{"approval_seed", []string{jupiter_signing.ApprovalSeedEnv + "=synthetic-secret-marker"}, "belongs in the dedicated signer process"},
		{"empty_wallet", []string{"TRADINGBOT_JUPITER_ENABLE_PREPARE=true"}, "TRADINGBOT_JUPITER_WALLET is required"},
		{"wallet_rpc_outside_production", []string{"TRADINGBOT_JUPITER_WALLET=" + solana.NewWallet().PublicKey().String(),
			"TRADINGBOT_SOLANA_RPC_URL=http://127.0.0.1:1"}, "wallet balance API requires TRADINGBOT_ENV=prod"},
		{"invalid_prepare_flag", []string{"TRADINGBOT_JUPITER_ENABLE_PREPARE=1"}, "TRADINGBOT_JUPITER_ENABLE_PREPARE must be true or false"},
		{"missing_execute_credentials", []string{"TRADINGBOT_JUPITER_ENABLE_EXECUTE=true"}, "Jupiter execution requires RPC"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			output, err := runCommand(t, binary, tt.environment)
			if err == nil || !strings.Contains(string(output), tt.message) || strings.Contains(string(output), "synthetic-secret-marker") {
				t.Fatalf("unexpected startup result: %v, output=%s", err, output)
			}
		})
	}
}

func TestAutotradeCommand_Disabled(t *testing.T) {
	binary := buildCommand(t, "jupiter-autotrade")
	t.Run("disabled", func(t *testing.T) {
		output, err := runCommand(t, binary, nil, "--tick")
		if err != nil || !strings.Contains(string(output), "scheduled Jupiter trading disabled") {
			t.Fatalf("disabled tick output = %s, error = %v", output, err)
		}
	})
	t.Run("development_success", func(t *testing.T) {
		environment := []string{"TRADINGBOT_ENV=dev", "TRADINGBOT_JUPITER_AUTOTRADE_ENABLED=true"}
		if output, err := runCommand(t, binary, environment, "--tick"); err != nil {
			t.Fatalf("development tick output = %s, error = %v", output, err)
		}
	})
	t.Run("invalid_environment", func(t *testing.T) {
		output, err := runCommand(t, binary, []string{"TRADINGBOT_ENV=production"}, "--tick")
		if err == nil || !strings.Contains(string(output), "TRADINGBOT_ENV must be dev or prod") {
			t.Fatalf("invalid environment output = %s, error = %v", output, err)
		}
	})
	t.Run("research_wallet_requires_explicit_production", func(t *testing.T) {
		output, err := runCommand(t, binary, nil, "--research-portfolio")
		if err == nil || !strings.Contains(string(output), "wallet research requires TRADINGBOT_ENV=prod") {
			t.Fatalf("research portfolio output = %s, error = %v", output, err)
		}
	})
}

func TestAutotradeCommand_RootEnvironment(t *testing.T) {
	binary := buildCommand(t, "jupiter-autotrade")
	root := t.TempDir()
	module := filepath.Join(root, "services", "venue-quotes")
	if err := os.MkdirAll(module, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "AGENTS.md"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("TRADINGBOT_ENV=invalid-fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := command(t, t.Context(), binary, nil, "--tick")
	cmd.Dir = module
	if output, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(output), "TRADINGBOT_ENV must be dev or prod") {
		t.Fatalf("expected the repository .env setting, got %v, output=%s", err, output)
	}
	cmd = command(t, t.Context(), binary, []string{"TRADINGBOT_ENV=dev"}, "--tick")
	cmd.Dir = module
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("process settings should take precedence: %v, output=%s", err, output)
	}
}

func TestReservationBridgeCommand_InvalidListen(t *testing.T) {
	binary := buildCommand(t, "jupiter-reservation-bridge")
	for _, tt := range []struct{ name, mode, address, errorText string }{
		{"development_disabled", "dev", "127.0.0.1:18087", "disabled in development"},
		{"public_default", "", "0.0.0.0:18087", "requires a numeric loopback address"},
		{"invalid_container_port", "prod", "0.0.0.0:18088", "requires a numeric loopback address"},
		{"nonlocal_address", "prod", "192.0.2.1:18087", "requires a numeric loopback address"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			environment := []string{"TRADINGBOT_ENV=" + tt.mode, "TRADINGBOT_JUPITER_RESERVATION_LISTEN=" + tt.address}
			output, err := runCommand(t, binary, environment, "--health")
			if err == nil || !strings.Contains(string(output), tt.errorText) {
				t.Fatalf("bridge health error = %v, output = %s", err, output)
			}
		})
	}
}

func TestKMSPreflightCommand_Success(t *testing.T) {
	binary := buildCommand(t, "jupiter-kms-preflight")
	wallet, approval, owner := solana.NewWallet(), solana.NewWallet(), solana.NewWallet()
	encoded := func(w *solana.Wallet) string {
		public := w.PublicKey()
		return base64.StdEncoding.EncodeToString(public[:])
	}
	configuration := []string{
		"TRADINGBOT_JUPITER_WALLET=" + wallet.PublicKey().String(),
		"TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY=" + encoded(approval),
		"TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY=" + encoded(owner),
		"TRADINGBOT_JUPITER_WALLET_KMS_KEY_ARN=arn:aws:kms:eu-central-1:123456789012:key/11111111-1111-4111-8111-111111111111",
		"TRADINGBOT_JUPITER_APPROVAL_KMS_KEY_ARN=arn:aws:kms:eu-central-1:123456789012:key/22222222-2222-4222-8222-222222222222",
	}
	t.Run("success", func(t *testing.T) {
		output, err := runCommand(t, binary, configuration)
		var got struct {
			ConfigurationValidated bool   `json:"configuration_validated"`
			PublicKeysVerified     bool   `json:"public_keys_verified"`
			ChallengesVerified     bool   `json:"challenges_verified"`
			Wallet                 string `json:"wallet"`
		}
		if err != nil || json.Unmarshal(output, &got) != nil || !got.ConfigurationValidated ||
			got.Wallet != wallet.PublicKey().String() || got.PublicKeysVerified || got.ChallengesVerified {
			t.Fatalf("preflight output = %s, error = %v", output, err)
		}
	})
	t.Run("empty_wallet", func(t *testing.T) {
		output, err := runCommand(t, binary, configuration[1:])
		if err == nil || !strings.Contains(string(output), "TRADINGBOT_JUPITER_WALLET must be a canonical Solana public address") {
			t.Fatalf("preflight output = %s, error = %v", output, err)
		}
	})
}

func buildCommand(t *testing.T, name string) string {
	t.Helper()
	output := filepath.Join(t.TempDir(), name)
	if runtime.GOOS == "windows" {
		output += ".exe"
	}
	build := exec.CommandContext(t.Context(), "go", "build", "-mod=readonly", "-o", output, "./cmd/"+name)
	build.Dir = ".."
	if raw, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build %s: %v\n%s", name, err, raw)
	}
	return output
}

func runCommand(t *testing.T, binary string, environment []string, args ...string) ([]byte, error) {
	t.Helper()
	return command(t, t.Context(), binary, environment, args...).CombinedOutput()
}

func command(t *testing.T, ctx context.Context, binary string, environment []string, args ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{}
	if root := os.Getenv("SystemRoot"); root != "" {
		cmd.Env = append(cmd.Env, "SystemRoot="+root)
	}
	cmd.Env = append(cmd.Env, environment...)
	return cmd
}

func startAdapterCommand(t *testing.T, binary string) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	cmd := command(t, ctx, binary, []string{
		"TRADINGBOT_ENV=dev", "TRADINGBOT_JUPITER_LISTEN=127.0.0.1:0",
		"TRADINGBOT_JUPITER_ENABLE_PREPARE=true", "TRADINGBOT_JUPITER_ENABLE_EXECUTE=true",
		jupiter_signing.WalletSeedEnv + "=synthetic-placeholder",
		"TRADINGBOT_JUPITER_API_KEY=synthetic-placeholder", "TRADINGBOT_SOLANA_RPC_URL=https://unconfigured.invalid",
	})
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	started := make(chan string, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			if _, address, found := strings.Cut(scanner.Text(), "address=127.0.0.1:"); found {
				port, _, _ := strings.Cut(address, " ")
				select {
				case started <- "http://127.0.0.1:" + port:
				default:
				}
			}
		}
		_ = cmd.Wait()
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})
	select {
	case address := <-started:
		return address
	case <-exited:
		t.Fatal("adapter exited before it started listening")
	case <-time.After(5 * time.Second):
		t.Fatal("adapter did not start listening")
	}
	return ""
}
