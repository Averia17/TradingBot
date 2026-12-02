package tests

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"tradingbot/trading-api/internal/phoenix_market"
)

const (
	phoenixStatusPath   = "/v1/view/exchange/status"
	phoenixConfigPath   = "/v1/view/exchange/market/NVDA"
	phoenixBookPath     = "/v1/view/orderbook/NVDA"
	phoenixStatsPath    = "/v1/market/NVDA/stats/latest"
	phoenixCalendarPath = "/v1/market/NVDA/next-market-calendar-transition"
)

func TestPhoenixMarketSnapshot(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		var bookSHA string
		client := startPhoenixMarket(t, func(bodies map[string]string) {
			bookSHA = fmt.Sprintf("%x", sha256.Sum256([]byte(bodies[phoenixBookPath])))
		})
		snapshot, err := client.Fetch(t.Context(), "NVDA")
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Symbol != "NVDA" || snapshot.MarkUSD != "152.92" || snapshot.IndexUSD != "152.83" ||
			snapshot.CurrentFundingPct != "0.000773098497399" || snapshot.MaxFundingPct != "0.2150467350807242" ||
			snapshot.TickUSD != "0.01" || snapshot.TakerFeeRate != "0.00035" || snapshot.MakerFeeRate != "0.00005" ||
			snapshot.FundingIntervalSeconds != 3600 || snapshot.MaxLeverage != 20 || snapshot.MaintenanceFactorBPS != "5000" ||
			snapshot.BaseLotDecimals != 3 || !snapshot.ExchangeGated || snapshot.IsolatedOnly {
			t.Fatalf("unexpected market snapshot: %+v", snapshot)
		}
		if snapshot.Slot != 9007199254740993 || len(snapshot.Bids) != 2 || len(snapshot.Asks) != 2 ||
			snapshot.Bids[0] != (phoenix_market.Level{PriceUSD: "152.92", Quantity: "6.558"}) ||
			snapshot.Asks[0] != (phoenix_market.Level{PriceUSD: "152.96", Quantity: "6.558"}) {
			t.Fatalf("orderbook lost exact slot, prices, or quantities: %+v", snapshot)
		}
		if len(snapshot.Sources) != 5 || snapshot.Sources[2].SHA256 != bookSHA ||
			!snapshot.ExternalSessionUntil.After(snapshot.AvailableAt) ||
			snapshot.ObservedAt.IsZero() || snapshot.ObservedAt.After(snapshot.AvailableAt) {
			t.Fatalf("invalid evidence or timing: %+v", snapshot)
		}
		raw := encode(t, snapshot.Sources)
		if snapshot.SHA256 != fmt.Sprintf("%x", sha256.Sum256(raw)) {
			t.Fatalf("snapshot digest does not bind source evidence: %s", snapshot.SHA256)
		}
	})
	for _, tc := range []struct {
		name        string
		path        string
		old         string
		replacement string
		wantErr     string
	}{
		{"inactive", phoenixStatusPath, `"active": true`, `"active": false`, "exchange is not active"},
		{"mismatched_market", phoenixConfigPath, `"symbol": "NVDA"`, `"symbol": "TSLA"`, "verified active equity"},
		{"after_hours", phoenixCalendarPath, `"currentState": "open"`, `"currentState": "afterHours"`, "external equity session"},
		{"stale_statistics", phoenixStatsPath, `"timestamp_ms":`, `"timestamp_ms": 1, "obsolete_timestamp_ms":`, "market statistics are stale"},
		{"crossed_book", phoenixBookPath, "152.96", "152.91", "book is crossed"},
		{"duplicate_quote", phoenixStatsPath, `"mark_price": 152.92`, `"mark_price": 152.92, "mark_price": 153`, "invalid Phoenix"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := startPhoenixMarket(t, func(bodies map[string]string) {
				if !strings.Contains(bodies[tc.path], tc.old) {
					t.Fatalf("fixture %s does not contain %q", tc.path, tc.old)
				}
				bodies[tc.path] = strings.Replace(bodies[tc.path], tc.old, tc.replacement, 1)
			})
			if _, err := client.Fetch(t.Context(), "NVDA"); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Fetch error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestPhoenixMarketRejectsRedirect(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != phoenixStatusPath {
			t.Errorf("unexpected request after redirect: %s", r.URL.Path)
		}
		http.Redirect(w, r, "/private/unchecked", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(server.Close)
	client, err := phoenix_market.NewWithHTTP(server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Fetch(t.Context(), "NVDA"); err == nil || !strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("Fetch error = %v, want redirect refusal", err)
	}
}

func startPhoenixMarket(t *testing.T, mutate func(map[string]string)) *phoenix_market.Client {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	stamps := strings.NewReplacer(
		"FIXTURE_MARK_MS", strconv.FormatInt(now.UnixMilli(), 10),
		"FIXTURE_LOADED_AT", now.Add(-time.Minute).Format(time.RFC3339),
		"FIXTURE_NEXT_AT", now.Add(8*time.Hour).Format(time.RFC3339),
	)
	raw := decode[map[string]json.RawMessage](t, fixture(t, "phoenix-public-snapshot"))
	bodies := make(map[string]string, len(raw))
	for path, document := range raw {
		bodies[path] = stamps.Replace(string(document))
	}
	if mutate != nil {
		mutate(bodies)
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := bodies[r.URL.Path]
		if !ok || r.Method != http.MethodGet || r.URL.RawQuery != "" ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Errorf("unexpected Phoenix request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	client, err := phoenix_market.NewWithHTTP(server.Client(), server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return client
}
