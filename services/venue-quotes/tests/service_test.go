package tests

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_http"
	"tradingbot/venue-quotes/internal/jupiter_reservation_http"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/quote_http"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	fixtureAPIKey = "jupiter-integration-test-fixture"
	executorToken = "jupiter-runtime-integration-test-token"
)

func TestMain(m *testing.M) {
	dir, err := filepath.Abs("testdata")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	const ref = "xstock_registry.json"
	raw, err := os.ReadFile(filepath.Join(dir, ref))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	sum := sha256.Sum256(raw)
	env := map[string]string{
		solana_balance.XStockRegistryRootEnv: dir,
		solana_balance.XStockRegistryRefEnv:  ref,
		solana_balance.XStockRegistryHashEnv: hex.EncodeToString(sum[:]),
	}
	if err := solana_balance.ConfigureXStockRegistry(func(key string) string { return env[key] }); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func newJupiterFixtureClient(t *testing.T, server *httptest.Server) *jupiter.Client {
	t.Helper()
	client := jupiter.NewWithTransport(fixtureAPIKey, newFixtureTransport(t, "api.jup.ag", server))
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func startHTTP(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	server.Client().Timeout = 12 * time.Second
	t.Cleanup(server.Close)
	return server
}

func setupReservationBridge(t *testing.T, reservation jupiter_signing.Reservation) *jupiter_reservation_http.Client {
	t.Helper()
	handler, err := jupiter_reservation_http.NewHandler(reservationBridgeSource{reservation}, executorToken)
	if err != nil {
		t.Fatal(err)
	}
	client, err := jupiter_reservation_http.NewClient(startHTTP(t, handler).URL, executorToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

func setupQuotes(t *testing.T, upstream http.Handler) *httptest.Server {
	t.Helper()
	stub := startHTTP(t, upstream)
	return startHTTP(t, quote_http.Handler(newJupiterFixtureClient(t, stub)))
}

func setupAdapter(t *testing.T, market http.Handler, rpc *httptest.Server, owner string) *httptest.Server {
	t.Helper()
	var chain *solana_balance.Client
	if rpc != nil {
		var err error
		chain, err = solana_balance.New(rpc.URL, owner, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(chain.CloseIdleConnections)
	}
	return serveAdapter(t, newJupiterFixtureClient(t, startHTTP(t, market)), chain, owner, nil)
}

func serveAdapter(t *testing.T, market *jupiter.Client, chain *solana_balance.Client, owner string, execution *jupiter_execution.Service) *httptest.Server {
	t.Helper()
	var balances jupiter_http.BalanceProvider
	var status jupiter_http.ChainStatusProvider
	var submission jupiter_http.SubmissionService
	if chain != nil {
		balances, status = chain, chain
	}
	if execution != nil {
		submission = execution
	}
	handler := jupiter_http.Handler(market, balances, owner)
	jupiter_http.RegisterTransactions(handler, status, submission, executorToken)
	return startHTTP(t, handler)
}

func numericLoopback(endpoint *url.URL) bool {
	ip := net.ParseIP(endpoint.Hostname())
	port, err := strconv.ParseUint(endpoint.Port(), 10, 16)
	return ip.IsLoopback() && err == nil && port > 0
}

func fixtureJournalURL(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("TRADINGBOT_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("set TRADINGBOT_TEST_DATABASE_URL for PostgreSQL integration")
	}
	endpoint, err := url.Parse(raw)
	if err != nil || (endpoint.Scheme != "postgresql" && endpoint.Scheme != "postgres") ||
		!numericLoopback(endpoint) || endpoint.User == nil || endpoint.User.Username() == "" || endpoint.Fragment != "" ||
		endpoint.Opaque != "" || strings.Count(endpoint.Path, "/") != 1 || len(endpoint.Path) < 2 {
		t.Fatal("the integration requires an explicit numeric loopback PostgreSQL URL")
	}
	query, err := url.ParseQuery(endpoint.RawQuery)
	if err != nil || len(query) > 1 || len(query["sslmode"]) != len(query) ||
		(query.Get("sslmode") != "" && query.Get("sslmode") != "disable") {
		t.Fatal("the integration refuses PostgreSQL URL routing overrides")
	}
	for _, name := range []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGDATABASE", "PGSERVICE", "PGSERVICEFILE", "PGOPTIONS", "PGTARGETSESSIONATTRS"} {
		if os.Getenv(name) != "" {
			t.Fatalf("clear %s before running the isolated database test", name)
		}
	}
	query.Set("sslmode", "disable")
	endpoint.RawQuery = query.Encode()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db, err := pgx.Connect(ctx, endpoint.String())
	if err != nil {
		t.Fatal("connect to isolated test PostgreSQL")
	}
	defer db.Close(ctx)
	schema := "jupiter_runtime_" + strings.ToLower(rand.Text())
	identifier := pgx.Identifier{schema}.Sanitize()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cleanupDB, err := pgx.Connect(cleanup, endpoint.String())
		if err != nil {
			t.Error("connect to PostgreSQL for integration cleanup")
			return
		}
		defer cleanupDB.Close(cleanup)
		if _, err := cleanupDB.Exec(cleanup, "DROP SCHEMA IF EXISTS "+identifier+" CASCADE"); err != nil {
			t.Error("drop isolated integration schema")
		}
	})
	if _, err := db.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal("create isolated integration schema")
	}
	if _, err := db.Exec(ctx, "SET search_path TO "+identifier); err != nil {
		t.Fatal("set isolated integration schema search path")
	}
	for _, name := range []string{
		filepath.Join("jupiter_execution", "001_attempts.sql"),
		filepath.Join("jupiter_execution", "002_settlement.sql"),
		filepath.Join("jupiter_execution", "003_failed_settlement.sql"),
		filepath.Join("jupiter_execution", "004_execution_transport.sql"),
		filepath.Join("jupiter_signing", "001_reservations.sql"),
		filepath.Join("jupiter_signing", "002_failed_settlement.sql"),
		filepath.Join("jupiter_signing", "003_wallet_exposure.sql"),
		filepath.Join("jupiter_phantom", "001_canary_runs.sql"),
	} {
		sql, err := os.ReadFile(filepath.Join("..", "internal", name))
		if err != nil {
			t.Fatalf("read Jupiter migration %s: %v", name, err)
		}
		if _, err := db.Exec(ctx, string(sql)); err != nil {
			t.Fatalf("apply Jupiter migration %s: %v", name, err)
		}
	}
	query.Set("search_path", schema)
	endpoint.RawQuery = query.Encode()
	return endpoint.String()
}

func openJournal(t *testing.T, ctx context.Context, dsn string) *jupiter_execution.Postgres {
	t.Helper()
	journal, err := jupiter_execution.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatalf("open Jupiter journal in isolated schema: %v", err)
	}
	return journal
}

func setupExecution(t *testing.T, dsn string, swap executionSwap, upstream, rpc *httptest.Server) (*httptest.Server, func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	journal := openJournal(t, ctx, dsn)
	t.Cleanup(journal.Close)
	owner := swap.approval.Owner
	chain, err := solana_balance.New(rpc.URL, owner, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.CloseIdleConnections)
	market := newJupiterFixtureClient(t, upstream)
	var execution *jupiter_execution.Service
	if swap.approval.ExecutionTransport == jupiter.SolanaRPCTransport {
		execution, err = jupiter_execution.NewRPC(journal, chain, owner, swap.approval.PolicySHA256, swap.public)
	} else {
		execution, err = jupiter_execution.New(journal, market, chain, owner, swap.approval.PolicySHA256, swap.public)
	}
	if err != nil {
		t.Fatal(err)
	}
	server := serveAdapter(t, market, chain, owner, execution)
	return server, func() {
		server.Close()
		journal.Close()
	}
}
func adapterCall[Result any](
	t *testing.T, ctx context.Context, server *httptest.Server, method, path string, body any, authorized bool, status int,
) Result {
	t.Helper()
	code, payload := adapterResponse(t, ctx, server, method, path, body, authorized)
	var result Result
	if code != status || json.Unmarshal(payload, &result) != nil {
		t.Fatalf("%s %s returned HTTP %d, want %d with valid JSON: %s", method, path, code, status, payload)
	}
	return result
}

func adapterResponse(
	t *testing.T, ctx context.Context, server *httptest.Server, method, path string, body any, authorized bool,
) (int, []byte) {
	t.Helper()
	status, payload, err := requestHTTP(ctx, server, method, path, body, authorized)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return status, payload
}

func requestHTTP(ctx context.Context, server *httptest.Server, method, path string, body any, authorized bool) (int, []byte, error) {
	var raw []byte
	if rawBody, ok := body.(string); ok {
		raw = []byte(rawBody)
	} else if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, server.URL+path, bytes.NewReader(raw))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Content-Type", "application/json")
	if authorized {
		request.Header.Set("Authorization", "Bearer "+executorToken)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, payload, err
}

func expectCode(t *testing.T, server *httptest.Server, method, path string, body any, authorized bool, status int, code string) {
	t.Helper()
	got := adapterCall[struct{ Code string }](t, t.Context(), server, method, path, body, authorized, status)
	if got.Code != code {
		t.Fatalf("%s %s error = %q, want %q", method, path, got.Code, code)
	}
}
