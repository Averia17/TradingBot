package tests

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/trading-api/internal/accounts"
	"tradingbot/trading-api/internal/accounts_http"
	"tradingbot/trading-api/internal/jobs"
	"tradingbot/trading-api/internal/paper_risk"
	"tradingbot/trading-api/internal/trading_api"
)

const (
	accountToken = "fixture-internal-token-0123456789"
	outboxToken  = "fixture-outbox-token-0123456789"
	accountID    = "e36eed0a-2a01-44ce-bd46-6f75c5352f7c"
	accountPath  = "/v1/paper/accounts/" + accountID
	jobsPath     = "/v1/research/jobs"
	jobID        = "f700cba3-c634-4204-8669-1acd78612431"
	jobPath      = jobsPath + "/" + jobID
	workerID     = "fixture-worker"
)

type endpoint struct {
	url    string
	client *http.Client
	token  string
}

func startHTTP(t *testing.T, handler http.Handler, token string) endpoint {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := server.Client()
	client.Timeout = 10 * time.Second
	return endpoint{url: server.URL, client: client, token: token}
}

type response struct {
	status int
	header http.Header
	body   []byte
}

func (s endpoint) do(ctx context.Context, method, path, contentType string, body []byte) (response, error) {
	request, err := http.NewRequestWithContext(ctx, method, s.url+path, bytes.NewReader(body))
	if err != nil {
		return response{}, err
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if s.token != "" {
		request.Header.Set("Authorization", "Bearer "+s.token)
	}
	reply, err := s.client.Do(request)
	if err != nil {
		return response{}, err
	}
	defer reply.Body.Close()
	raw, err := io.ReadAll(reply.Body)
	return response{reply.StatusCode, reply.Header, raw}, err
}

func (s endpoint) request(t *testing.T, method, path string, input any, want int) response {
	t.Helper()
	var body []byte
	if input != nil {
		if raw, ok := input.([]byte); ok {
			body = raw
		} else {
			body = encode(t, input)
		}
	}
	reply, err := s.do(t.Context(), method, path, "application/json", body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	if reply.status != want {
		t.Fatalf("%s %s = HTTP %d, want %d: %s", method, path, reply.status, want, reply.body)
	}
	return reply
}

func requireError(t *testing.T, reply response, code string) {
	t.Helper()
	value := decode[struct{ Error string }](t, reply.body)
	if value.Error != code {
		t.Fatalf("error = %q, want %q (%s)", value.Error, code, reply.body)
	}
}

func encode(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func decode[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode response: %v: %s", err, raw)
	}
	return value
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func database(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TRADINGBOT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TRADINGBOT_TEST_DATABASE_URL to run with PostgreSQL")
	}
	return isolatedDatabase(t, dsn, "trading_api_")
}

func isolatedDatabase(t *testing.T, dsn, prefix string) string {
	t.Helper()
	uri, err := url.Parse(dsn)
	if err != nil || (uri.Scheme != "postgres" && uri.Scheme != "postgresql") {
		t.Fatal("test PostgreSQL configuration must be a PostgreSQL URI")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal("connect to integration PostgreSQL")
	}
	schema := prefix + strings.ToLower(rand.Text())
	identifier := pgx.Identifier{schema}.Sanitize()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+identifier+" CASCADE"); err != nil {
			t.Errorf("drop integration schema: %v", err)
		}
		if err := conn.Close(ctx); err != nil {
			t.Errorf("close integration database: %v", err)
		}
	})
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal(err)
	}
	query := uri.Query()
	query.Set("search_path", schema)
	uri.RawQuery = query.Encode()
	return uri.String()
}

func startAccounts(t *testing.T, dsn string) endpoint {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store, err := accounts.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return startHTTP(t, accounts_http.NewHandler(store, accountToken, accounts.NewOutboxHandler(store, outboxToken), nil), accountToken)
}

type serviceConfig struct {
	dsn      string
	accounts endpoint
}

func startService(t *testing.T, cfg serviceConfig) endpoint {
	t.Helper()
	var paper trading_api.PaperAccountStore
	if cfg.accounts.url != "" {
		ledger, err := accounts_http.NewClient(cfg.accounts.url, accountToken)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(ledger.Close)
		paper = ledger
	}
	if cfg.dsn == "" {
		return startHTTP(t, trading_api.NewHandlerWithPaper(time.Hour, time.Now, nil, paper), "")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store, err := jobs.Open(ctx, cfg.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return startHTTP(t, trading_api.NewHandlerWithPaper(time.Hour, time.Now, store, paper), "")
}

func startPortfolioRefresh(t *testing.T) endpoint {
	t.Helper()
	return portfolioRefreshFixture(t, false)(nil)
}

func portfolioRefreshFixture(t *testing.T, held bool, extraEnv ...string) func([]string, ...string) endpoint {
	t.Helper()
	return portfolioRefreshFixtureWithProfile(t, held, "", extraEnv...)
}

func portfolioRefreshFixtureWithProfile(t *testing.T, held bool, profile string, extraEnv ...string) func([]string, ...string) endpoint {
	t.Helper()
	owner := startAccounts(t, database(t))
	createAccount(t, owner, "1000")
	if held {
		order := reserveOrder(t, owner, buyOrder())
		owner.request(t, http.MethodPost, accountPath+"/orders/"+order.OrderID+"/resolve", accounts.ResolutionRequest{
			AccountID: accountID, OrderID: order.OrderID, EventID: testID(21), Outcome: "partially_filled",
			QuantityRaw: "1", GrossUSD: "3.33333330", FeeUSD: "0.00000001", ObservedAt: order.CreatedAt,
		}, 200)
	}
	root := t.TempDir()
	at := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	write := func(name string, value object) string {
		t.Helper()
		raw := encode(t, value)
		if err := os.WriteFile(filepath.Join(root, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", sha256.Sum256(raw))
	}
	var entries, records []object
	for _, target := range [][2]string{{"NVDA", "nvidia"}, {"AAPL", "apple"}, {"TSLA", "tesla"}, {"MSFT", "microsoft"}, {"AMD", "amd"}} {
		entries = append(entries, object{"symbol": target[0], "security_id": target[1], "effective_at": at,
			"available_at": at, "record_providers": []string{"fixture"}})
		if target[0] == "NVDA" {
			entries[len(entries)-1]["instrument"] = buyOrder().Instrument
		}
		addRecord := func(kind string, payload object) {
			records = append(records, object{"kind": kind, "symbol": target[0], "provider": "fixture", "record_id": kind,
				"revision": 1, "event_time": at, "available_at": at, "ingested_at": at,
				"payload": payload})
		}
		addRecord("listing", object{"security_id": target[1], "effective_at": at, "status": "listed", "source_sha256": strings.Repeat("b", 64)})
		if target[0] != "MSFT" {
			addRecord("bar", object{"security_id": target[1], "close": "100"})
		}
		if target[0] != "AMD" {
			addRecord("filing", object{"security_id": target[1]})
			addRecord("news", object{"security_id": target[1]})
		}
	}
	registrySHA := write("registry.json", object{"schema_version": "0.1", "universe_provider": "fixture", "entries": entries})
	marketSHA := write("market.json", object{"schema_version": "0.1", "source_mode": "local_archive",
		"records": records})
	policy := paper_risk.Policy{Version: "fixture-v1", MaxOrderUSD: "100", MinFreeCashUSD: "20",
		MaxPositionBPS: 2500, MaxGroupBPS: 5000, MaxGrossBPS: 8000, MaxFeeBPS: 30, MaxMarkAgeSeconds: 120,
		Instruments: []paper_risk.InstrumentRule{{Instrument: buyOrder().Instrument, Symbol: "NVDA", Group: "tech"}}}
	input := object{
		"schema_version": "0.1", "policy": policy, "max_market_age_hours": 1,
		"marks":         []paper_risk.Mark{{Instrument: buyOrder().Instrument, PriceUSD: "100", At: at, AvailableAt: at}},
		"data_manifest": object{"ref": "market.json", "sha256": marketSHA},
	}
	if profile != "" {
		input["strategy_profile"] = profile
	}
	write("current.json", input)
	token := strings.Repeat("a", 64)
	env := []string{
		"TRADINGBOT_DATABASE_URL=" + database(t), "TRADINGBOT_ACCOUNTS_URL=" + owner.url,
		"TRADINGBOT_PAPER_INTERNAL_TOKEN=" + accountToken,
		"TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN=" + strings.Repeat("b", 64),
		"TRADINGBOT_RESEARCH_WORKER_TOKEN=" + strings.Repeat("c", 64),
		"TRADINGBOT_TELEGRAM_RESEARCH_ACCOUNT_ID=" + accountID, "TRADINGBOT_TELEGRAM_RESEARCH_WATCHLIST=NVDA=nvidia",
		"TRADINGBOT_TELEGRAM_RESEARCH_ARCHIVE_ROOT=" + root, "TRADINGBOT_TELEGRAM_RESEARCH_INPUT_REF=current.json",
		"TRADINGBOT_TELEGRAM_RESEARCH_REFRESH_TOKEN=" + token,
		"TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF=registry.json",
		"TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256=" + registrySHA,
	}
	env = append(env, extraEnv...)
	return func(args []string, overrides ...string) endpoint {
		api := startTradingAPIWithArgs(t, args, append(slices.Clone(env), overrides...)...)
		api.token = token
		return api
	}
}
