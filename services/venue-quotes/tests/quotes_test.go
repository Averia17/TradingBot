package tests

import (
	"net/http"
	"strings"
	"testing"

	"tradingbot/venue-quotes/internal/quotes"
)

const quoteJSON = `{"network":"solana-mainnet","input_mint":"` + usdcMint + `","output_mint":"` + usdtMint + `","in_amount":"100000000"}`

func TestQuotes_Success(t *testing.T) {
	server := setupQuotes(t, mockQuote(t, usdcMint, usdtMint, "100000000", "67800123", "67500000"))
	got := adapterCall[quotes.Observation](t, t.Context(), server, http.MethodPost, "/v1/quotes", quoteJSON, false, http.StatusOK)
	if got.InputMint != usdcMint || got.OutputMint != usdtMint || got.InAmount != "100000000" ||
		got.OutAmount != "67800123" || got.MinOutAmount != "67500000" || got.Firmness != "indicative" ||
		got.Provider != "jupiter" || got.RequestedAt.IsZero() || got.ObservedAt.Before(got.RequestedAt) {
		t.Fatalf("quote = %+v", got)
	}
}

func TestQuoteRoundTrip_Success(t *testing.T) {
	server := setupQuotes(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("inputMint") == usdcMint {
			mockQuote(t, usdcMint, usdtMint, "100000000", "67800123", "67500000")(w, r)
			return
		}
		mockQuote(t, usdtMint, usdcMint, "67800123", "99876543", "99800000")(w, r)
	}))
	got := adapterCall[quotes.RoundTripObservation](t, t.Context(), server, http.MethodPost, "/v1/quotes/round-trip", quoteJSON, false, http.StatusOK)
	if got.Sell.InAmount != got.Buy.OutAmount || got.QuoteCostRaw != "123457" || got.QuoteCostBPS != "12.3457" {
		t.Fatalf("round-trip = %+v", got)
	}
}

func TestJupiterZRoundTrip(t *testing.T) {
	const path = "/v1/quotes/round-trip/jupiterz"
	for _, tt := range []struct{ name, sellRouter string }{
		{"success", "jupiterz"},
		{"unexpected_sell_router", "metis"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			buy := mockJupiterZQuote(t, usdcMint, usdtMint, "100000000", "67800123", "jupiterz")
			sell := mockJupiterZQuote(t, usdtMint, usdcMint, "67800123", "99123456", tt.sellRouter)
			server := setupQuotes(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("inputMint") == usdcMint {
					buy(w, r)
					return
				}
				sell(w, r)
			}))
			if tt.sellRouter != "jupiterz" {
				expectCode(t, server, http.MethodPost, path, quoteJSON, false, http.StatusBadGateway, "quote_provider_unavailable")
				return
			}
			got := adapterCall[quotes.RoundTripObservation](t, t.Context(), server, http.MethodPost, path, quoteJSON, false, http.StatusOK)
			if got.Buy.Route != "jupiterz" || got.Sell.Route != "jupiterz" ||
				got.Sell.InAmount != got.Buy.OutAmount || got.QuoteCostRaw != "876544" || got.QuoteCostBPS != "87.6544" {
				t.Fatalf("JupiterZ round-trip = %+v", got)
			}
		})
	}
}

func TestQuotesDoesNotServeOrderBooks(t *testing.T) {
	server := setupQuotes(t, noProviderCalls(t))
	response, err := server.Client().Get(server.URL + "/v1/order-book?symbol=NVDA")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("order book response status = %d, want %d", response.StatusCode, http.StatusNotFound)
	}
}

func TestQuotes_InvalidRequest(t *testing.T) {
	server := setupQuotes(t, noProviderCalls(t))
	for _, tt := range []struct {
		name, body string
	}{
		{"empty_body", ""},
		{"unknown_field", strings.Replace(quoteJSON, "in_amount", "taker", 1)},
		{"duplicate_field", strings.Replace(quoteJSON, `"network":`, `"network":"solana-mainnet","network":`, 1)},
		{"invalid_network", strings.Replace(quoteJSON, "solana-mainnet", "solana-devnet", 1)},
		{"numeric_amount", strings.Replace(quoteJSON, `"100000000"`, "100000000", 1)},
		{"overflow_amount", strings.Replace(quoteJSON, "100000000", "18446744073709551616", 1)},
		{"noncanonical_amount", strings.Replace(quoteJSON, "100000000", "0100000000", 1)},
		{"trailing_object", quoteJSON + "{}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			expectCode(t, server, http.MethodPost, "/v1/quotes", tt.body, false, http.StatusBadRequest, "invalid_quote_request")
		})
	}
	t.Run("oversized_body", func(t *testing.T) {
		expectCode(t, server, http.MethodPost, "/v1/quotes", quoteJSON+strings.Repeat(" ", 1024), false, http.StatusRequestEntityTooLarge, "request_too_large")
	})
}

func TestQuotes_ProviderError(t *testing.T) {
	for _, tt := range []struct {
		name, body   string
		status, want int
		code         string
	}{
		{"rate_limit", "private upstream response", 429, 429, "quote_provider_rate_limited"},
		{"redirect", "", 307, 502, "quote_provider_unavailable"},
		{"oversized_response", strings.Repeat(" ", 129<<10), 200, 502, "quote_provider_unavailable"},
		{"invalid_output_mint", quoteResult(usdcMint, usdcMint, "100000000", "67800123", "67500000"), 200, 502, "quote_provider_unavailable"},
		{"invalid_minimum", quoteResult(usdcMint, usdtMint, "100000000", "67800123", "67800124"), 200, 502, "quote_provider_unavailable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := setupQuotes(t, providerResponse(tt.status, tt.body))
			problem := adapterCall[struct{ Code, Category, Detail, Action string }](t, t.Context(), server,
				http.MethodPost, "/v1/quotes", quoteJSON, false, tt.want)
			category := "dependency"
			if tt.want == http.StatusTooManyRequests {
				category = "limit"
			}
			if problem.Code != tt.code || problem.Category != category || problem.Detail == "" ||
				problem.Action == "" || strings.Contains(problem.Detail, "private upstream response") {
				t.Fatalf("unexpected quote problem: %+v", problem)
			}
		})
	}
}
