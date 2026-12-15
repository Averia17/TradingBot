package tests

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/journal"
)

const (
	shortHTTPToken = "fixture-short-execution-token-2026"
	shortOrderID   = "243887364101"
)

func TestShortExecutionDisabled(t *testing.T) {
	if handler, err := execution.Handler(true, shortHTTPToken, nil, &journal.Store{}, nil); err == nil || handler != nil {
		t.Fatal("enabled service accepted a missing venue adapter")
	}
	venue := &testShortVenue{}
	server := startShortHTTP(t, false, venue, nil)
	health := decodeShortHTTP[struct {
		Mode    string `json:"execution_mode"`
		Enabled *bool  `json:"shorts_enabled"`
	}](t, shortHTTPRequest(t, server, http.MethodGet, "/healthz", "", nil, http.StatusOK))
	if health.Mode != "live" || health.Enabled == nil || *health.Enabled {
		t.Fatalf("unexpected disabled health: %+v", health)
	}
	for _, request := range []struct{ method, path string }{
		{http.MethodPost, "/v1/shorts"},
		{http.MethodGet, "/v1/shorts/intent-1"},
		{http.MethodPost, "/v1/shorts/intent-1/submit"},
		{http.MethodPost, "/v1/shorts/intent-1/reconcile"},
	} {
		raw := shortHTTPRequest(t, server, request.method, request.path, shortHTTPToken, nil, http.StatusForbidden)
		requireShortError(t, raw, "shorts_disabled")
	}
	if venue.calls() != 0 {
		t.Fatal("disabled service called the venue")
	}
}

func TestShortExecutionDurableHTTP(t *testing.T) {
	dsn := shortDatabase(t)
	venue := &testShortVenue{}
	venue.timeout.Store(true)
	store := openShortStore(t, dsn)
	server := startShortHTTP(t, true, venue, store)
	const base = "/v1/shorts"
	const idPath = "/v1/shorts/intent-1"
	intent := testOpenShort()
	body := shortJSON(t, intent)
	requireShortError(t, shortHTTPRequest(t, server, http.MethodPost, base, "", body, http.StatusUnauthorized), "unauthorized")
	for _, mode := range []string{"paper", "research"} {
		nonLive := intent
		nonLive.Mode = mode
		raw := shortHTTPRequest(t, server, http.MethodPost, base, shortHTTPToken, shortJSON(t, nonLive), http.StatusBadRequest)
		requireShortError(t, raw, "invalid_live_short_intent")
	}
	if venue.calls() != 0 {
		t.Fatal("an unauthenticated or non-live order reached the venue")
	}

	prepared := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, server, http.MethodPost, base,
		shortHTTPToken, body, http.StatusCreated))
	if prepared.ID != intent.ID || prepared.Status != journal.Prepared || prepared.IntentHash != execution.Digest(body) ||
		prepared.Signature != "" || venue.prepared.Load() != 1 {
		t.Fatalf("unexpected prepared attempt: %+v", prepared)
	}
	replayed := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, server, http.MethodPost, base,
		shortHTTPToken, body, http.StatusOK))
	if !bytes.Equal(replayed.Prepared, prepared.Prepared) || replayed.Status != journal.Prepared ||
		venue.prepared.Load() != 1 {
		t.Fatalf("preparation replay changed the attempt: %+v", replayed)
	}
	conflict := intent
	conflict.Quantity = "2"
	requireShortError(t, shortHTTPRequest(t, server, http.MethodPost, base, shortHTTPToken, shortJSON(t, conflict),
		http.StatusConflict), "intent_conflict")
	requireShortError(t, shortSubmit(t, server, idPath, "invalid-signature", http.StatusBadRequest), "signed_message_mismatch")
	if venue.broadcast.Load() != 0 {
		t.Fatal("invalid signature reached broadcast")
	}

	const signed = "signed-transaction-1"
	unknown := decodeShortHTTP[journal.Entry](t, shortSubmit(t, server, idPath, signed, http.StatusAccepted))
	if unknown.Status != journal.Unknown || unknown.Signature != strings.Repeat("2a", 32) || unknown.OrderID != "" ||
		unknown.SignedHash != execution.Digest([]byte(signed)) ||
		venue.rechecked.Load() != 1 || venue.broadcast.Load() != 1 {
		t.Fatalf("submission timeout lost the durable attempt: %+v", unknown)
	}
	stillUnknown := decodeShortHTTP[journal.Entry](t, shortSubmit(t, server, idPath, signed, http.StatusOK))
	if stillUnknown.Status != journal.Unknown || stillUnknown.Signature != unknown.Signature ||
		venue.rechecked.Load() != 1 || venue.broadcast.Load() != 1 {
		t.Fatalf("replayed transaction was broadcast again: %+v", stillUnknown)
	}
	requireShortError(t, shortSubmit(t, server, idPath, "signed-transaction-2", http.StatusConflict), "intent_conflict")
	second := intent
	second.ID = "intent-2"
	requireShortError(t, shortHTTPRequest(t, server, http.MethodPost, base,
		shortHTTPToken, shortJSON(t, second), http.StatusConflict), "intent_conflict")

	venueAfterRestart := &testShortVenue{}
	restarted := startShortHTTP(t, true, venueAfterRestart, openShortStore(t, dsn))
	venueAfterRestart.finality.Store(2)
	pending := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, restarted, http.MethodPost, idPath+"/reconcile",
		shortHTTPToken, nil, http.StatusAccepted))
	if pending.Status != journal.Unknown || pending.OrderID != "" || len(pending.Evidence) != 0 {
		t.Fatalf("attempt reached terminal state without a venue order ID: %+v", pending)
	}
	loaded := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, restarted, http.MethodGet, idPath, shortHTTPToken, nil, http.StatusOK))
	if loaded.Status != journal.Unknown || loaded.OrderID != "" || loaded.SignedHash != unknown.SignedHash ||
		loaded.Signature != unknown.Signature || venueAfterRestart.broadcast.Load() != 0 {
		t.Fatalf("unknown attempt did not survive service restart: %+v", loaded)
	}
	requireShortError(t, shortHTTPRequest(t, restarted, http.MethodPost, base,
		shortHTTPToken, shortJSON(t, second), http.StatusConflict), "intent_conflict")
}

func TestShortExecutionAcknowledgedOrderHTTP(t *testing.T) {
	dsn := shortDatabase(t)
	venue := &testShortVenue{}
	venue.refuseRecheck.Store(true)
	server := startShortHTTP(t, true, venue, openShortStore(t, dsn))
	intent := testOpenShort()
	body := shortJSON(t, intent)
	shortHTTPRequest(t, server, http.MethodPost, "/v1/shorts", shortHTTPToken, body, http.StatusCreated)
	const path = "/v1/shorts/intent-1"
	requireShortError(t, shortSubmit(t, server, path, "signed-transaction-1", http.StatusUnprocessableEntity),
		"venue_preflight_refused")
	staged := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, server, http.MethodGet, path, shortHTTPToken, nil, http.StatusOK))
	if staged.Status != journal.Prepared || staged.Signature != "" || venue.rechecked.Load() != 1 || venue.broadcast.Load() != 0 {
		t.Fatalf("refused recheck changed or sent the attempt: %+v", staged)
	}
	venue.refuseRecheck.Store(false)
	submitted := decodeShortHTTP[journal.Entry](t, shortSubmit(t, server, path, "signed-transaction-1", http.StatusAccepted))
	if submitted.Status != journal.Submitted || submitted.Signature != strings.Repeat("2a", 32) ||
		submitted.OrderID != shortOrderID ||
		venue.rechecked.Load() != 2 || venue.broadcast.Load() != 1 {
		t.Fatalf("successful recheck did not send the signed attempt: %+v", submitted)
	}

	venueAfterRestart := &testShortVenue{}
	restarted := startShortHTTP(t, true, venueAfterRestart, openShortStore(t, dsn))
	loaded := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, restarted, http.MethodGet, path, shortHTTPToken, nil, http.StatusOK))
	if loaded.Status != journal.Submitted || loaded.OrderID != shortOrderID || loaded.Signature != submitted.Signature {
		t.Fatalf("venue order ID did not survive service restart: %+v", loaded)
	}
	replayed := decodeShortHTTP[journal.Entry](t, shortSubmit(t, restarted, path, "signed-transaction-1", http.StatusOK))
	if replayed.Status != journal.Submitted || replayed.OrderID != shortOrderID || venueAfterRestart.broadcast.Load() != 0 {
		t.Fatalf("replayed acknowledgement triggered another broadcast: %+v", replayed)
	}
	for _, stage := range []int32{0, 1} {
		venueAfterRestart.finality.Store(stage)
		pending := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, restarted, http.MethodPost, path+"/reconcile",
			shortHTTPToken, nil, http.StatusAccepted))
		if pending.Status != journal.Submitted || pending.OrderID != shortOrderID || len(pending.Evidence) != 0 {
			t.Fatalf("attempt reached terminal state without final fill evidence: %+v", pending)
		}
	}
	venueAfterRestart.finality.Store(2)
	final := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, restarted, http.MethodPost, path+"/reconcile",
		shortHTTPToken, nil, http.StatusOK))
	evidence := decodeShortHTTP[execution.Reconciliation](t, final.Evidence)
	if final.Status != journal.Finalized || final.OrderID != shortOrderID || evidence.Signature != submitted.Signature ||
		!evidence.Finalized || evidence.Failed || len(evidence.Fills) != 1 ||
		evidence.Fills[0] != (execution.Fill{ID: "fill-1", Quantity: "1", PriceUSD: "152.9", FeeUSDC: "0.05"}) {
		t.Fatalf("unexpected final execution evidence: %+v", final)
	}
	second := intent
	second.ID = "intent-2"
	ready := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, restarted, http.MethodPost, "/v1/shorts",
		shortHTTPToken, shortJSON(t, second), http.StatusCreated))
	if ready.ID != second.ID || ready.Status != journal.Prepared {
		t.Fatalf("scope was not released after final reconciliation: %+v", ready)
	}
}

func testOpenShort() execution.Intent {
	return execution.Intent{
		Version: execution.Version, Mode: "live", ID: "intent-1", Venue: "test-venue",
		Action: execution.OpenShort, Symbol: "NVDA", MarketID: "market-nvda-fixture",
		Quantity: "1", LimitPriceUSD: "152.9", CollateralUSDC: "150", Leverage: 1,
		ResearchSHA256: strings.Repeat("a", 64),
		ExpiresAt:      time.Now().UTC().Truncate(time.Microsecond).Add(2 * time.Minute),
	}
}

type testShortVenue struct {
	prepared      atomic.Int32
	rechecked     atomic.Int32
	broadcast     atomic.Int32
	reconciled    atomic.Int32
	finality      atomic.Int32
	timeout       atomic.Bool
	refuseRecheck atomic.Bool
}

func (*testShortVenue) Venue() string { return "test-venue" }
func (*testShortVenue) Scope() string { return "fixture.isolated" }

func (v *testShortVenue) calls() int32 {
	return v.prepared.Load() + v.rechecked.Load() + v.broadcast.Load() + v.reconciled.Load()
}

func (v *testShortVenue) Prepare(_ context.Context, intent execution.Intent) (execution.Prepared, error) {
	v.prepared.Add(1)
	msg := []byte("venue-fixture:unsigned:" + intent.ID)
	return execution.Prepared{
		Intent: intent, MessageBase64: base64.StdEncoding.EncodeToString(msg),
		MessageSHA256: execution.Digest(msg), ExpiresAt: intent.ExpiresAt.Add(-time.Second),
	}, nil
}

func (*testShortVenue) VerifySigned(_ execution.Prepared, input string) (execution.Signed, error) {
	var signature string
	switch input {
	case "signed-transaction-1":
		signature = strings.Repeat("2a", 32)
	case "signed-transaction-2":
		signature = strings.Repeat("3a", 32)
	default:
		return execution.Signed{}, errors.New("unverified fixture signature")
	}
	payload := []byte(input)
	return execution.Signed{Signature: signature, SHA256: execution.Digest(payload), Payload: payload}, nil
}

func (v *testShortVenue) Recheck(context.Context, execution.Prepared) error {
	v.rechecked.Add(1)
	if v.refuseRecheck.Load() {
		return errors.New("fixture venue state changed")
	}
	return nil
}

func (v *testShortVenue) Broadcast(context.Context, execution.Signed) (execution.Submission, error) {
	v.broadcast.Add(1)
	if v.timeout.Load() {
		return execution.Submission{}, context.DeadlineExceeded
	}
	return execution.Submission{OrderID: shortOrderID}, nil
}

func (v *testShortVenue) Reconcile(_ context.Context, _ execution.Prepared, signature, orderID string) (execution.Reconciliation, error) {
	v.reconciled.Add(1)
	if orderID == "" {
		return execution.Reconciliation{Signature: signature}, nil
	}
	if orderID != shortOrderID {
		return execution.Reconciliation{}, errors.New("unexpected fixture venue order ID")
	}
	finality := v.finality.Load()
	result := execution.Reconciliation{Signature: signature, Finalized: finality > 0}
	if finality == 2 {
		result.Fills = []execution.Fill{{ID: "fill-1", Quantity: "1", PriceUSD: "152.9", FeeUSDC: "0.05"}}
	}
	return result, nil
}

func startShortHTTP(t *testing.T, enabled bool, venue execution.Adapter, store *journal.Store) *httptest.Server {
	t.Helper()
	handler, err := execution.Handler(enabled, shortHTTPToken, venue, store, nil)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	server.Client().Timeout = 5 * time.Second
	t.Cleanup(server.Close)
	return server
}

func shortSubmit(t *testing.T, server *httptest.Server, path, signed string, status int) []byte {
	t.Helper()
	body := shortJSON(t, map[string]string{"signed_transaction_base64": signed})
	return shortHTTPRequest(t, server, http.MethodPost, path+"/submit", shortHTTPToken, body, status)
}

func shortHTTPRequest(t *testing.T, server *httptest.Server, method, path, token string, body []byte, status int) []byte {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), method, server.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	if err != nil || response.StatusCode != status {
		t.Fatalf("%s %s = %d %s (%v), want %d", method, path, response.StatusCode, raw, err, status)
	}
	return raw
}

func shortJSON(t *testing.T, value any) []byte {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func decodeShortHTTP[T any](t *testing.T, raw []byte) T {
	t.Helper()
	var value T
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode response: %s (%v)", raw, err)
	}
	return value
}

func requireShortError(t *testing.T, raw []byte, code string) {
	t.Helper()
	value := decodeShortHTTP[map[string]string](t, raw)
	if value["error"] != code {
		t.Fatalf("error response = %s, want %s", raw, code)
	}
}

func shortDatabase(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("TRADINGBOT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set TRADINGBOT_TEST_DATABASE_URL for short execution PostgreSQL integration")
	}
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
	schema := "short_execution_" + strings.ToLower(rand.Text())
	identifier := pgx.Identifier{schema}.Sanitize()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := conn.Exec(ctx, "DROP SCHEMA IF EXISTS "+identifier+" CASCADE"); err != nil {
			t.Error("drop isolated PostgreSQL schema")
		}
		if err := conn.Close(ctx); err != nil {
			t.Error("close integration PostgreSQL connection")
		}
	})
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal("create isolated PostgreSQL schema")
	}
	query := uri.Query()
	query.Set("search_path", schema)
	uri.RawQuery = query.Encode()
	return uri.String()
}

func openShortStore(t *testing.T, dsn string) *journal.Store {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store, err := journal.Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}
