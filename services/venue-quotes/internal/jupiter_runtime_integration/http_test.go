package jupiter_runtime_integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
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
)

const (
	fixtureAPIKey = "jupiter-integration-test-fixture"
	executorToken = "jupiter-runtime-integration-test-token"
)

// fixtureTransport keeps the real Jupiter client wire protocol but has no
// route to the public provider. Every adapter call is served by a local TCP
// listener, including the substituted Jupiter provider.
type fixtureTransport struct {
	local     *url.URL
	transport *http.Transport
}

func newJupiterFixtureClient(t *testing.T, server *httptest.Server) *jupiter.Client {
	t.Helper()
	local, err := url.Parse(server.URL)
	if err != nil || local.Scheme != "http" || !numericLoopback(local) {
		t.Fatal("Jupiter fixture requires a numeric loopback listener")
	}
	transport := &http.Transport{
		MaxResponseHeaderBytes: 16 << 10,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != local.Host {
				return nil, errors.New("Jupiter test transport refuses non-fixture traffic")
			}
			return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, address)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return jupiter.NewWithTransport(fixtureAPIKey, fixtureTransport{local: local, transport: transport})
}

func (transport fixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" || request.URL.Host != "api.jup.ag" ||
		request.URL.User != nil || request.URL.Fragment != "" || request.URL.Opaque != "" {
		return nil, errors.New("unexpected origin in Jupiter test transport")
	}
	forward := request.Clone(request.Context())
	forward.URL.Scheme, forward.URL.Host = transport.local.Scheme, transport.local.Host
	forward.Host = transport.local.Host
	return transport.transport.RoundTrip(forward)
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
		t.Fatal("TRADINGBOT_TEST_DATABASE_URL is required for the local validator integration")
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
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	db, err := pgx.Connect(ctx, endpoint.String())
	if err != nil {
		t.Fatal("connect to isolated test PostgreSQL")
	}
	schema := "jupiter_runtime_" + strings.ToLower(rand.Text())
	identifier := pgx.Identifier{schema}.Sanitize()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer db.Close(cleanup)
		if _, err := db.Exec(cleanup, "DROP SCHEMA IF EXISTS "+identifier+" CASCADE"); err != nil {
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
		filepath.Join("jupiter_signing", "001_reservations.sql"),
	} {
		sql, err := os.ReadFile(filepath.Join("..", name))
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

func adapterCall[Result any](
	t *testing.T, ctx context.Context, server *httptest.Server, method, path string, body any, authorized bool, status int,
) Result {
	t.Helper()
	code, payload := adapterResponse(t, ctx, server, method, path, body, authorized)
	var result Result
	if code != status || json.Unmarshal(payload, &result) != nil {
		t.Fatalf("adapter %s %s returned HTTP %d; expected %d and valid JSON: %s", method, path, code, status, payload)
	}
	return result
}

func adapterResponse(
	t *testing.T, ctx context.Context, server *httptest.Server, method, path string, body any, authorized bool,
) (int, []byte) {
	t.Helper()
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
	}
	request, err := http.NewRequestWithContext(ctx, method, server.URL+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	if authorized {
		request.Header.Set("Authorization", "Bearer "+executorToken)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("adapter %s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, payload
}
