package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestPrice_Success(t *testing.T) {
	server := setupAdapter(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/price/v3?ids="+usdcMint || r.Header.Get("x-api-key") != fixtureAPIKey {
			t.Errorf("unexpected Jupiter price request %s %s", r.Method, r.URL.RequestURI())
		}
		fmt.Fprintf(w, `{%q:{"usdPrice":1.2345678901234567890123456789012300e-6,"blockId":9007199254740993,"decimals":6}}`, usdcMint)
	}), nil, "")
	got := adapterCall[jupiter.Price](t, t.Context(), server, http.MethodGet, "/v1/price?mint="+usdcMint, nil, false, http.StatusOK)
	if got.USDPrice != "0.00000123456789012345678901234567890123" || got.BlockID != 9007199254740993 ||
		got.Mint != usdcMint || got.Decimals != 6 || got.ObservedAt.Before(got.RequestedAt) {
		t.Fatalf("price = %+v", got)
	}
}

func TestPrice_InvalidResponse(t *testing.T) {
	for _, tt := range []struct{ name, entry string }{
		{"missing_price", `{"blockId":1,"decimals":0}`},
		{"invalid_exponent", `{"usdPrice":1e99999999,"blockId":1,"decimals":0}`},
		{"invalid_decimals", `{"usdPrice":1,"blockId":1,"decimals":256}`},
		{"empty_block", `{"usdPrice":1,"blockId":0,"decimals":0}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			body := fmt.Sprintf(`{%q:%s}`, usdcMint, tt.entry)
			server := setupAdapter(t, providerResponse(http.StatusOK, body), nil, "")
			expectCode(t, server, http.MethodGet, "/v1/price?mint="+usdcMint, nil, false, http.StatusBadGateway, "provider_unavailable")
		})
	}
}

func TestPrepareSwap_Success(t *testing.T) {
	for _, side := range []string{"BUY", "SELL"} {
		t.Run(side, func(t *testing.T) {
			input, output := usdcMint, usdtMint
			if side == "SELL" {
				input, output = output, input
			}
			server := setupAdapter(t, mockPreparedSwap(t, input, output, false), nil, fixtureOwner)
			request := jupiter.SwapRequest{Side: side, AssetMint: usdtMint, InAmount: "100000000", MinOutAmount: "67000000", SlippageBPS: 50}
			got := adapterCall[jupiter.PreparedSwap](t, t.Context(), server, http.MethodPost, "/v1/swaps/prepare", request, false, http.StatusOK)
			if got.State != "prepared" || got.Side != side || got.InputMint != input || got.OutputMint != output ||
				got.Owner != fixtureOwner || got.InAmount != request.InAmount || got.MinOutAmount != "67500000" ||
				got.TransactionBase64 != "AQIDBA==" || got.SignatureFeeLamports != "5000" ||
				got.PriorityFeeLamports != "9007199254740993" {
				t.Fatalf("prepared swap = %+v", got)
			}
		})
	}
}

func TestPrepareSwap_ProviderError(t *testing.T) {
	t.Run("minimum_output", func(t *testing.T) {
		server := setupAdapter(t, mockPreparedSwap(t, usdcMint, usdtMint, false), nil, fixtureOwner)
		request := jupiter.SwapRequest{Side: "BUY", AssetMint: usdtMint, InAmount: "100000000", MinOutAmount: "67500001", SlippageBPS: 50}
		expectCode(t, server, http.MethodPost, "/v1/swaps/prepare", request, false, http.StatusUnprocessableEntity, "minimum_output_not_met")
	})
	t.Run("invalid_gasless_order", func(t *testing.T) {
		server := setupAdapter(t, mockPreparedSwap(t, usdcMint, usdtMint, true), nil, fixtureOwner)
		request := jupiter.SwapRequest{Side: "BUY", AssetMint: usdtMint, InAmount: "100000000", MinOutAmount: "67000000", SlippageBPS: 50}
		expectCode(t, server, http.MethodPost, "/v1/swaps/prepare", request, false, http.StatusBadGateway, "provider_unavailable")
	})
}

func TestAdapter_InvalidRequest(t *testing.T) {
	server := setupAdapter(t, noProviderCalls(t), nil, fixtureOwner)
	for _, tt := range []struct{ name, path, body, code string }{
		{"empty_mint", "/v1/price", "", "invalid_price_request"},
		{"invalid_mint", "/v1/price?mint=SOL", "", "invalid_price_request"},
		{"duplicate_mint", "/v1/price?mint=" + usdcMint + "&mint=" + usdtMint, "", "invalid_price_request"},
		{"invalid_fresh", "/v1/balances?fresh=false", "", "invalid_balance_request"},
		{"invalid_signature", "/v1/swaps/status?signature=", "", "invalid_transaction_status_request"},
		{"empty_swap", "/v1/swaps/prepare", "{}", "invalid_swap_request"},
		{"invalid_side", "/v1/swaps/prepare", `{"side":"HOLD","asset_mint":"` + usdtMint + `","in_amount":"10","min_out_amount":"9","slippage_bps":50}`, "invalid_swap_request"},
		{"invalid_slippage", "/v1/swaps/prepare", `{"side":"BUY","asset_mint":"` + usdtMint + `","in_amount":"10","min_out_amount":"9","slippage_bps":10001}`, "invalid_swap_request"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			method := http.MethodGet
			if tt.body != "" {
				method = http.MethodPost
			}
			expectCode(t, server, method, tt.path, tt.body, false, http.StatusBadRequest, tt.code)
		})
	}
}

func TestAdapter_DisabledRoutes(t *testing.T) {
	server := setupAdapter(t, noProviderCalls(t), nil, "")
	for _, tt := range []struct{ method, path, code string }{
		{http.MethodGet, "/v1/balances", "balance_not_configured"},
		{http.MethodGet, "/v1/swaps/status?signature=" + fixtureSignature, "transaction_status_not_configured"},
		{http.MethodPost, "/v1/swaps/prepare", "swap_preparation_disabled"},
		{http.MethodPost, "/v1/swaps/execute", "swap_execution_disabled"},
	} {
		t.Run(tt.code, func(t *testing.T) {
			expectCode(t, server, tt.method, tt.path, nil, false, http.StatusServiceUnavailable, tt.code)
		})
	}
}

func TestBalances_Success(t *testing.T) {
	var reads atomic.Int32
	rpc := mockRPC(t, func(_ *http.Request, method string, params []json.RawMessage) string {
		reads.Add(1)
		return balanceResult(t, method, params)
	})
	server := setupAdapter(t, noProviderCalls(t), rpc, fixtureOwner)
	got := adapterCall[solana_balance.Snapshot](t, t.Context(), server, http.MethodGet, "/v1/balances", nil, false, http.StatusOK)
	if got.Owner != fixtureOwner || got.Commitment != "finalized" || got.Native.AmountLamports != largestAmount ||
		got.Native.Slot != 11 || len(got.TokenPrograms) != 2 || got.TokenPrograms[0].Slot != 12 || got.TokenPrograms[1].Slot != 13 ||
		len(got.TokenPrograms[0].Accounts) != 1 || got.TokenPrograms[0].Accounts[0].AmountRaw != largestAmount {
		t.Fatalf("snapshot = %+v", got)
	}
	cached := adapterCall[solana_balance.Snapshot](t, t.Context(), server, http.MethodGet, "/v1/balances", nil, false, http.StatusOK)
	if !cached.ObservedAt.Equal(got.ObservedAt) || reads.Load() != 3 {
		t.Fatalf("cached snapshot = %+v, RPC calls = %d", cached, reads.Load())
	}
	adapterCall[solana_balance.Snapshot](t, t.Context(), server, http.MethodGet, "/v1/balances?fresh=true", nil, false, http.StatusOK)
	if reads.Load() != 6 {
		t.Fatalf("fresh balance did not reach RPC, %d calls", reads.Load())
	}
}

func TestBalances_FreshProviderError(t *testing.T) {
	var fail atomic.Bool
	rpc := mockRPC(t, func(_ *http.Request, method string, params []json.RawMessage) string {
		if fail.Load() {
			return ""
		}
		return balanceResult(t, method, params)
	})
	server := setupAdapter(t, noProviderCalls(t), rpc, fixtureOwner)
	adapterCall[solana_balance.Snapshot](t, t.Context(), server, http.MethodGet, "/v1/balances", nil, false, http.StatusOK)
	fail.Store(true)
	for _, path := range []string{"/v1/balances?fresh=true", "/v1/balances"} {
		expectCode(t, server, http.MethodGet, path, nil, false, http.StatusBadGateway, "provider_unavailable")
	}
}

func TestTransactionStatus_Success(t *testing.T) {
	for _, tt := range []struct{ name, signatureStatus, txError string }{
		{"unknown", "null", ""},
		{"confirmed", `{"slot":44,"confirmationStatus":"confirmed","err":null}`, ""},
		{"finalized_success", `{"slot":44,"confirmationStatus":"finalized","err":null}`, "null"},
		{"finalized_failure", `{"slot":44,"confirmationStatus":"finalized","err":{"InstructionError":[1,"Custom"]}}`, `{"InstructionError":[1,"Custom"]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rpc := mockRPC(t, transactionStatusResult(t, tt.signatureStatus, tt.txError))
			server := setupAdapter(t, noProviderCalls(t), rpc, fixtureOwner)
			got := adapterCall[solana_balance.TransactionStatus](t, t.Context(), server, http.MethodGet, "/v1/swaps/status?signature="+fixtureSignature, nil, false, http.StatusOK)
			if got.State != tt.name || got.Signature != fixtureSignature || got.ContextSlot != 45 || got.ObservedAt.IsZero() {
				t.Fatalf("transaction status = %+v", got)
			}
			if strings.HasPrefix(tt.name, "finalized") && (got.FeeLamports == nil || *got.FeeLamports != largestAmount) {
				t.Fatalf("transaction fee = %v", got.FeeLamports)
			}
		})
	}
}

func TestTransactionStatus_InvalidProviderResponse(t *testing.T) {
	rpc := mockRPC(t, transactionStatusResult(t, `{"slot":44,"confirmationStatus":"finalized","err":null}`, `"AccountInUse"`))
	server := setupAdapter(t, noProviderCalls(t), rpc, fixtureOwner)
	expectCode(t, server, http.MethodGet, "/v1/swaps/status?signature="+fixtureSignature, nil, false, http.StatusBadGateway, "provider_unavailable")
}

func TestAdapter_MarketBusy(t *testing.T) {
	const capacity = 4
	entered, release := make(chan struct{}, capacity), make(chan struct{})
	rpc := mockRPC(t, func(_ *http.Request, method string, params []json.RawMessage) string {
		return balanceResult(t, method, params)
	})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case entered <- struct{}{}:
		case <-r.Context().Done():
			return
		}
		select {
		case <-release:
			fmt.Fprintf(w, `{%q:{"usdPrice":1,"blockId":1,"decimals":6}}`, usdcMint)
		case <-r.Context().Done():
		}
	})
	server := setupAdapter(t, upstream, rpc, fixtureOwner)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	var requests sync.WaitGroup
	defer func() {
		close(release)
		cancel()
		requests.Wait()
	}()
	pricePath := "/v1/price?mint=" + usdcMint
	outcome := make(chan error, capacity)
	for range capacity {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+pricePath, nil)
		if err != nil {
			t.Fatal(err)
		}
		requests.Go(func() {
			response, err := server.Client().Do(request)
			if response != nil {
				response.Body.Close()
			}
			outcome <- err
		})
	}
	for range capacity {
		select {
		case <-entered:
		case err := <-outcome:
			t.Fatalf("market request completed before saturating capacity: %v", err)
		case <-ctx.Done():
			t.Fatal("market provider capacity was never reached")
		}
	}
	expectCode(t, server, http.MethodGet, pricePath, nil, false, http.StatusServiceUnavailable, "adapter_busy")
	adapterCall[solana_balance.Snapshot](t, ctx, server, http.MethodGet, "/v1/balances", nil, false, http.StatusOK)
}
