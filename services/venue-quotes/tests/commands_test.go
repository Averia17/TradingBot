package tests

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/solana_balance"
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

func TestAutotradeCommand_InspectBuildRouteWithMountedKey(t *testing.T) {
	binary := buildCommand(t, "jupiter-autotrade")
	apiKeyPath := filepath.Join(t.TempDir(), "jupiter_api_key")
	if err := os.WriteFile(apiKeyPath, []byte("synthetic-inspection-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	environment := []string{
		"TRADINGBOT_ENV=prod",
		"TRADINGBOT_JUPITER_WALLET=" + fixtureOwner,
		"TRADINGBOT_JUPITER_API_KEY_FILE=" + apiKeyPath,
		"TRADINGBOT_SOLANA_RPC_URL=invalid",
	}
	output, err := runCommand(t, binary, environment, "--inspect-build-route", "--exact-price", "BUY", "10000000", nvdaMint, nvdaPool, "48", "orca_whirlpool")
	if err == nil || !strings.Contains(string(output), "mainnet Solana RPC is not configured") || strings.Contains(string(output), "synthetic-inspection-key") {
		t.Fatalf("mounted key was not accepted before validating the RPC endpoint: %v, output=%s", err, output)
	}
}

func TestAutotradeCommand_InspectBuildRouteRejectsUnsupportedVenue(t *testing.T) {
	binary := buildCommand(t, "jupiter-autotrade")
	output, err := runCommand(t, binary, nil, "--inspect-build-route", "--exact-price", "BUY", "10000000", nvdaMint, nvdaPool, "48", "unknown_venue")
	if err == nil || !strings.Contains(string(output), "unsupported Jupiter Build venue") {
		t.Fatalf("unsupported venue inspection: error=%v output=%s", err, output)
	}
}

func TestAutotradeCommand_RejectsUnpinnedRegistry(t *testing.T) {
	binary := buildCommand(t, "jupiter-autotrade")
	dir, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	output, err := runCommand(t, binary, []string{
		solana_balance.XStockRegistryRootEnv + "=" + dir,
		solana_balance.XStockRegistryRefEnv + "=xstock_registry.json",
		solana_balance.XStockRegistryHashEnv + "=" + strings.Repeat("0", 64),
	}, "--watchlist-access")
	if err == nil || !strings.Contains(string(output), "invalid or unverified Solana stock identity registry") {
		t.Fatalf("unpinned registry was not rejected: %v, output=%s", err, output)
	}
}

func TestAutotradeCommand_Health(t *testing.T) {
	binary := buildCommand(t, "jupiter-autotrade")
	for _, status := range []int{http.StatusNoContent, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server := startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/healthz" {
					t.Errorf("unexpected readiness probe: %s %s", r.Method, r.URL.Path)
				}
				w.WriteHeader(status)
			}))
			environment := []string{"TRADINGBOT_JUPITER_HEALTH_LISTEN=" + strings.TrimPrefix(server.URL, "http://")}
			if output, err := runCommand(t, binary, environment, "--health"); (err == nil) != (status == http.StatusNoContent) {
				t.Fatalf("readiness HTTP %d: error=%v output=%s", status, err, output)
			}
		})
	}
}

func TestAutotradeCommand_StartupGrace(t *testing.T) {
	binary := buildCommand(t, "jupiter-autotrade")
	alert := make(chan struct{}, 1)
	outbox := startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case alert <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	cmd := command(t, ctx, binary, []string{
		"TRADINGBOT_ENV=prod",
		"TRADINGBOT_JUPITER_HEALTH_LISTEN=" + address,
		"TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL=postgres://localhost/reservations",
		"TRADINGBOT_JUPITER_SUBMISSION_DATABASE_URL=postgres://localhost/submissions",
		"TRADINGBOT_ALERT_TOKEN=" + strings.Repeat("a", 32),
		"TRADINGBOT_ALERT_URL=" + outbox.URL + "/v1/operations/alerts",
	}, "--serve")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	deadline := time.Now().Add(5 * time.Second)
	for {
		response, err := client.Get("http://" + address + "/healthz")
		if err == nil {
			response.Body.Close()
			if response.StatusCode != http.StatusServiceUnavailable {
				t.Fatalf("startup health status = %d, want 503", response.StatusCode)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("startup health listener unavailable: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case <-alert:
		t.Fatal("an incomplete preflight triggered an alert during startup")
	case <-time.After(3 * time.Second):
	}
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
