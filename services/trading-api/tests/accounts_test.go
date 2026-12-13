package tests

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"tradingbot/trading-api/internal/accounts"
)

func testID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func createAccount(t *testing.T, api endpoint, cash string) {
	t.Helper()
	api.request(t, http.MethodPost, "/v1/paper/accounts", accounts.CreateAccount{ID: accountID, InitialCashUSD: cash}, 201)
}

func buyOrder() accounts.ReservationRequest {
	return accounts.ReservationRequest{
		AccountID: accountID, SnapshotVersion: 1, OrderID: testID(11), DecisionID: testID(12), QuoteID: testID(13),
		Side: "BUY", Instrument: accounts.Instrument{ID: "fixture:NVDA", RegistryVersion: "v1"},
		QuantityRaw: "3", GrossUSD: "10.00000001", MaxFeeUSD: "0.00000003",
		ExpiresAt: time.Now().UTC().Add(time.Minute).Truncate(time.Microsecond),
	}
}

func reserveOrder(t *testing.T, api endpoint, input accounts.ReservationRequest) accounts.Order {
	t.Helper()
	return decode[accounts.Order](t, api.request(t, http.MethodPost, accountPath+"/orders", input, 201).body)
}

func checkAccount(t *testing.T, api endpoint, cash, reserved, quantity string, version int64) {
	t.Helper()
	got := decode[accounts.Account](t, api.request(t, http.MethodGet, accountPath, nil, 200).body)
	if got.CashUSD != cash || got.ReservedCashUSD != reserved || got.Version != version {
		t.Errorf("account = cash %s, reserved %s, version %d; want %s, %s, %d", got.CashUSD, got.ReservedCashUSD, got.Version, cash, reserved, version)
	}
	if quantity != "" && (len(got.Positions) != 1 || got.Positions[0].QuantityRaw != quantity) {
		t.Errorf("positions = %+v, want quantity %s", got.Positions, quantity)
	}
}

func TestPaperPartialFillSuccess(t *testing.T) {
	api := startAccounts(t, database(t))
	createAccount(t, api, "20")
	order := reserveOrder(t, api, buyOrder())
	path := accountPath + "/orders/" + order.OrderID
	partial := accounts.ResolutionRequest{
		AccountID: accountID, OrderID: order.OrderID, EventID: testID(21), Outcome: "partially_filled",
		QuantityRaw: "1", GrossUSD: "3.33333330", FeeUSD: "0.00000001", ObservedAt: order.CreatedAt,
	}
	api.request(t, http.MethodPost, path+"/resolve", partial, 200)
	checkAccount(t, api, "16.66666669", "6.6666667", "1", 3)
}

func TestPaperUnknownOrderSuccess(t *testing.T) {
	dsn := database(t)
	api := startAccounts(t, dsn)
	createAccount(t, api, "20")
	order := reserveOrder(t, api, buyOrder())
	path := accountPath + "/orders/" + order.OrderID
	api.request(t, http.MethodPost, path+"/resolve", accounts.ResolutionRequest{
		AccountID: accountID, OrderID: order.OrderID, EventID: testID(22), Outcome: "unknown",
	}, 200)

	restarted := startAccounts(t, dsn)
	checkAccount(t, restarted, "20", "10.00000004", "", 3)
}

func TestPaperReservationErrors(t *testing.T) {
	api := startAccounts(t, database(t))
	createAccount(t, api, "1")
	for _, tc := range []struct {
		name   string
		mutate func(*accounts.ReservationRequest)
		status int
		code   string
	}{
		{"insufficient_funds", func(_ *accounts.ReservationRequest) {}, 409, "paper_insufficient_funds"},
		{"expired_quote", func(i *accounts.ReservationRequest) { i.GrossUSD, i.ExpiresAt = "0.5", time.Now().Add(-time.Second) }, 409, "paper_quote_expired"},
		{"stale_snapshot", func(i *accounts.ReservationRequest) { i.SnapshotVersion = 2 }, 409, "paper_snapshot_stale"},
		{"invalid_amount", func(i *accounts.ReservationRequest) { i.GrossUSD = "0.000000001" }, 400, "invalid_paper_request"},
		{"invalid_account", func(i *accounts.ReservationRequest) { i.AccountID = testID(98) }, 400, "invalid_paper_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := buyOrder()
			tc.mutate(&input)
			reply := api.request(t, http.MethodPost, accountPath+"/orders", input, tc.status)
			requireError(t, reply, tc.code)
			if tc.name == "insufficient_funds" {
				failure := decode[struct{ Category, Reason, Action string }](t, reply.body)
				if failure.Category != "limit" || failure.Reason != "paper_insufficient_cash" || failure.Action == "" {
					t.Fatalf("unexpected reserve failure: %s", reply.body)
				}
			}
		})
	}
	checkAccount(t, api, "1", "0", "", 1)
}

func TestPaperReservationConcurrentSuccess(t *testing.T) {
	api := startAccounts(t, database(t))
	createAccount(t, api, "20")
	input := buyOrder()
	type attempt struct {
		reply response
		err   error
	}
	results := make(chan attempt, 4)
	for i := range cap(results) {
		order := input
		order.OrderID = testID(100 + i)
		body := encode(t, order)
		go func() {
			reply, err := api.do(t.Context(), http.MethodPost, accountPath+"/orders", "application/json", body)
			results <- attempt{reply, err}
		}()
	}
	accepted := 0
	for range cap(results) {
		got := <-results
		switch {
		case got.err != nil:
			t.Error(got.err)
		case got.reply.status == 201:
			accepted++
		case got.reply.status == 409:
			requireError(t, got.reply, "paper_snapshot_stale")
		default:
			t.Errorf("reserve = %d %s", got.reply.status, got.reply.body)
		}
	}
	if accepted != 1 {
		t.Fatalf("accepted reservations = %d, want 1", accepted)
	}
	checkAccount(t, api, "20", "10.00000004", "", 2)
}

func TestPaperReconciliationSuccess(t *testing.T) {
	ledger := startAccounts(t, database(t))
	api := startService(t, serviceConfig{accounts: ledger})
	createAccount(t, api, "20")
	order := reserveOrder(t, api, buyOrder())
	path := accountPath + "/orders/" + order.OrderID
	api.request(t, http.MethodPost, path+"/resolve", accounts.ResolutionRequest{
		AccountID: accountID, OrderID: order.OrderID, EventID: testID(23), Outcome: "unknown",
	}, 200)
	seen := accounts.ReconciliationObservation{
		Version: accounts.ReconciliationVersion, Source: accounts.ReconciliationSource, AccountID: accountID,
		OrderID: order.OrderID, QuoteID: order.QuoteID, ObservationID: testID(41), Outcome: "filled",
		ObservedAt: order.CreatedAt, ReceivedAt: order.CreatedAt,
		QuantityRaw: "3", GrossUSD: order.GrossUSD, FeeUSD: "0.00000001",
	}
	raw, err := json.MarshalIndent(seen, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(raw)
	envelope := func(payload []byte) object {
		return object{"observation_base64": payload, "observation_sha256": hex.EncodeToString(digest[:])}
	}
	const reconcile = "/internal/v1/paper/reconcile"
	t.Run("invalid_digest", func(t *testing.T) {
		ledger.request(t, http.MethodPost, reconcile, envelope(append(bytes.Clone(raw), '\n')), 400)
	})
	t.Run("success", func(t *testing.T) {
		ledger.request(t, http.MethodPost, reconcile, envelope(raw), 200)
		checkAccount(t, api, "9.99999998", "0", "3", 4)
	})
}

func TestPaperSaleSuccess(t *testing.T) {
	api := startAccounts(t, database(t))
	createAccount(t, api, "20")
	input := buyOrder()
	order := reserveOrder(t, api, input)
	resolve := func(order accounts.Order, event int, gross, fee string) {
		t.Helper()
		api.request(t, http.MethodPost, accountPath+"/orders/"+order.OrderID+"/resolve", accounts.ResolutionRequest{
			AccountID: accountID, OrderID: order.OrderID, EventID: testID(event), Outcome: "filled",
			GrossUSD: gross, FeeUSD: fee, ObservedAt: order.CreatedAt,
		}, 200)
	}
	resolve(order, 25, "10.00000001", "0.00000003")
	input.Side, input.SnapshotVersion = "SELL", 3
	input.OrderID, input.QuoteID, input.DecisionID = testID(26), testID(27), testID(28)
	input.GrossUSD, input.MaxFeeUSD = "15", "0.25"
	sale := reserveOrder(t, api, input)
	before := decode[accounts.Account](t, api.request(t, http.MethodGet, accountPath, nil, 200).body)
	if before.CashUSD != "9.99999996" || len(before.Positions) != 1 || before.Positions[0].ReservedQuantityRaw != "3" {
		t.Fatalf("sale credited cash before a fill or lost its inventory reserve: %+v", before)
	}
	resolve(sale, 29, "15", "0.25")
	closed := decode[accounts.Account](t, api.request(t, http.MethodGet, accountPath, nil, 200).body)
	if closed.CashUSD != "24.74999996" || len(closed.Positions) != 0 || closed.Version != 5 {
		t.Fatalf("closed position = %+v", closed)
	}
	cutoff := time.Now().UTC().Format(time.RFC3339Nano)
	reply := api.request(t, http.MethodGet, accountPath+"/outcomes?as_of="+cutoff, nil, 200)
	result := decode[struct {
		Realized string `json:"realized_net_pnl_usd"`
	}](t, reply.body)
	if result.Realized != "4.74999996" {
		t.Fatalf("realized P&L = %q, want 4.74999996", result.Realized)
	}
}
