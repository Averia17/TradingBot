package tests

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const executePath = "/v1/swaps/execute"

func TestExecution_ConcurrentReplay(t *testing.T) {
	dsn := fixtureJournalURL(t)
	swap := newExecutionSwap(t, false)
	var finalized atomic.Bool
	rpc := mockRPC(t, swap.rpcResponse(t, &finalized, false, nil))
	started, release := make(chan struct{}), make(chan struct{})
	var sends atomic.Int32
	upstream := startHTTP(t, mockExecute(t, swap, &sends, started, release))
	server, _ := setupExecution(t, dsn, swap, upstream, rpc)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	request := swap.request(t, swap.approval)
	result := executeAsync(ctx, server, request)
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("request did not reach provider")
	}

	attemptPath := "/v1/swaps/attempts/" + swap.approval.IntentID
	claimed := adapterCall[jupiter_execution.Receipt](t, ctx, server, http.MethodGet, attemptPath, nil, true, http.StatusOK)
	if claimed.Signature != swap.signature || claimed.ProviderStatus != "unknown" || claimed.ProviderObservedAt != nil {
		t.Fatalf("receipt while provider is pending = %+v", claimed)
	}
	duplicate := adapterCall[jupiter_execution.Receipt](t, ctx, server, http.MethodPost, executePath, request, true, http.StatusAccepted)
	assertReplay(t, claimed, duplicate)
	changed := swap.approval
	changed.ProviderRequestID = "changed-order"
	expectCode(t, server, http.MethodPost, executePath, swap.request(t, changed), true, http.StatusConflict, "swap_attempt_conflict")
	close(release)
	sent := <-result
	if sent.err != nil || sent.status != http.StatusAccepted || sent.receipt.ProviderCode == nil || *sent.receipt.ProviderCode != -1001 {
		t.Fatalf("provider result = %+v", sent)
	}
	assertReplay(t, claimed, sent.receipt)
}

func TestExecution_RestartReplay(t *testing.T) {
	dsn := fixtureJournalURL(t)
	swap := newExecutionSwap(t, false)
	rpc := mockRPC(t, swap.rpcResponse(t, new(atomic.Bool), false, nil))
	var sends atomic.Int32
	upstream := startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sends.Add(1)
		providerResponse(http.StatusOK, `{"code":-1001,"status":"Failed"}`)(w, r)
	}))
	server, stop := setupExecution(t, dsn, swap, upstream, rpc)
	request := swap.request(t, swap.approval)
	receipt := adapterCall[jupiter_execution.Receipt](t, t.Context(), server, http.MethodPost, executePath, request, true, http.StatusAccepted)
	stop()
	server, _ = setupExecution(t, dsn, swap, upstream, rpc)
	replay := adapterCall[jupiter_execution.Receipt](t, t.Context(), server, http.MethodPost, executePath, request, true, http.StatusAccepted)
	assertReplay(t, receipt, replay)
	if replay.ProviderObservedAt == nil || sends.Load() != 1 {
		t.Fatalf("receipt after restart = %+v, provider sends = %d", replay, sends.Load())
	}
}

func TestSettlement_Success(t *testing.T) {
	dsn := fixtureJournalURL(t)
	swap := newExecutionSwap(t, false)
	var finalized atomic.Bool
	rpc := mockRPC(t, swap.rpcResponse(t, &finalized, false, nil))
	upstream := startHTTP(t, providerResponse(http.StatusOK, `{"code":-1001,"status":"Failed"}`))
	server, _ := setupExecution(t, dsn, swap, upstream, rpc)
	adapterCall[jupiter_execution.Receipt](t, t.Context(), server, http.MethodPost, executePath, swap.request(t, swap.approval), true, http.StatusAccepted)
	attemptPath := "/v1/swaps/attempts/" + swap.approval.IntentID
	expectCode(t, server, http.MethodGet, attemptPath+"/settlement", nil, true, http.StatusConflict, "swap_settlement_pending")
	finalized.Store(true)
	proof := adapterCall[solana_balance.Settlement](t, t.Context(), server, http.MethodGet, attemptPath+"/settlement", nil, true, http.StatusOK)
	if proof.Signature != swap.signature || proof.InputAmount != "20" || proof.OutputAmount != "25" ||
		proof.FeeLamports != "5000" || proof.TransactionSlot != 44 {
		t.Fatalf("settlement = %+v", proof)
	}
	finalized.Store(false)
	persisted := adapterCall[solana_balance.Settlement](t, t.Context(), server, http.MethodGet, attemptPath+"/settlement", nil, true, http.StatusOK)
	if persisted != proof {
		t.Fatalf("persisted settlement = %+v", persisted)
	}
}

func TestExecution_RequestError(t *testing.T) {
	dsn := fixtureJournalURL(t)
	swap := newExecutionSwap(t, false)
	rpc := mockRPC(t, func(_ *http.Request, method string, _ []json.RawMessage) string {
		t.Errorf("unexpected RPC call %s", method)
		return ""
	})
	server, _ := setupExecution(t, dsn, swap, startHTTP(t, noProviderCalls(t)), rpc)
	request := swap.request(t, swap.approval)
	expired := swap.approval
	expired.ExpiresAt = time.Now().Add(-time.Minute).UTC()
	wrongHash := swap.approval
	terms := *swap.approval.Settlement
	wrongHash.Settlement = &terms
	wrongHash.SignedTransactionSHA256 = strings.Repeat("3", 64)
	wrongHash.Settlement.SignedTransactionSHA256 = wrongHash.SignedTransactionSHA256
	tampered := request
	tampered.ApprovalSignature = base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize))

	for _, tt := range []struct {
		name       string
		body       any
		authorized bool
		status     int
		code       string
	}{
		{"missing_auth", request, false, 401, "executor_authentication_required"},
		{"empty_body", "{}", true, 400, "invalid_execution_request"},
		{"invalid_signature", tampered, true, 403, "swap_approval_rejected"},
		{"invalid_payload_binding", swap.request(t, wrongHash), true, 403, "swap_approval_rejected"},
		{"expired_approval", swap.request(t, expired), true, 422, "swap_approval_expired"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			expectCode(t, server, http.MethodPost, executePath, tt.body, tt.authorized, tt.status, tt.code)
		})
	}
	expectCode(t, server, http.MethodGet, "/v1/swaps/attempts/"+swap.approval.IntentID, nil, true, http.StatusNotFound, "swap_attempt_not_found")
}

func TestFailedSettlement_Success(t *testing.T) {
	dsn := fixtureJournalURL(t)
	swap := newExecutionSwap(t, false)
	var finalized atomic.Bool
	rpc := mockRPC(t, swap.rpcResponse(t, &finalized, true, nil))
	upstream := startHTTP(t, providerResponse(http.StatusOK, `{"code":-1001,"status":"Failed"}`))
	server, _ := setupExecution(t, dsn, swap, upstream, rpc)
	adapterCall[jupiter_execution.Receipt](t, t.Context(), server, http.MethodPost, executePath, swap.request(t, swap.approval), true, http.StatusAccepted)

	attemptPath := "/v1/swaps/attempts/" + swap.approval.IntentID
	expectCode(t, server, http.MethodGet, attemptPath+"/failed-settlement", nil, true, http.StatusConflict, "swap_settlement_pending")
	finalized.Store(true)
	proof := adapterCall[solana_balance.FailedSettlement](t, t.Context(), server, http.MethodGet, attemptPath+"/failed-settlement", nil, true, http.StatusOK)
	if proof.Signature != swap.signature || proof.GenesisHash != mainnetGenesis || proof.FeeLamports != "5000" || proof.TransactionSlot != 44 {
		t.Fatalf("failed settlement = %+v", proof)
	}
	finalized.Store(false)
	expectCode(t, server, http.MethodGet, attemptPath+"/settlement", nil, true, http.StatusUnprocessableEntity, "swap_settlement_failed")
}

func TestDirectExecution_Success(t *testing.T) {
	for _, status := range []string{"unknown", "accepted"} {
		t.Run(status, func(t *testing.T) {
			dsn := fixtureJournalURL(t)
			swap := newExecutionSwap(t, true)
			var sends atomic.Int32
			var finalized atomic.Bool
			rpc := mockRPC(t, swap.rpcResponse(t, &finalized, false, func() string {
				sends.Add(1)
				if status == "accepted" {
					return `"` + swap.signature + `"`
				}
				return ""
			}))
			upstream := startHTTP(t, noProviderCalls(t))
			server, stop := setupExecution(t, dsn, swap, upstream, rpc)
			request := swap.request(t, swap.approval)
			receipt := adapterCall[jupiter_execution.Receipt](t, t.Context(), server, http.MethodPost, executePath, request, true, http.StatusAccepted)
			if receipt.ProviderStatus != status || receipt.ProviderRequestID != "" || receipt.SchemaVersion != "2" ||
				receipt.ExecutionTransport != "solana_rpc" || receipt.Signature != swap.signature {
				t.Fatalf("direct RPC receipt = %+v", receipt)
			}
			stop()
			server, _ = setupExecution(t, dsn, swap, upstream, rpc)
			replay := adapterCall[jupiter_execution.Receipt](t, t.Context(), server, http.MethodPost, executePath, request, true, http.StatusAccepted)
			if sends.Load() != 1 {
				t.Fatalf("direct RPC sends = %d, want 1", sends.Load())
			}
			assertReplay(t, receipt, replay)
			settlementPath := "/v1/swaps/attempts/" + swap.approval.IntentID + "/settlement"
			expectCode(t, server, http.MethodGet, settlementPath, nil, true, http.StatusConflict, "swap_settlement_pending")
			finalized.Store(true)
			proof := adapterCall[solana_balance.Settlement](t, t.Context(), server, http.MethodGet, settlementPath, nil, true, http.StatusOK)
			if proof.Signature != swap.signature || proof.InputAmount != "20" || proof.OutputAmount != "25" ||
				proof.FeeLamports != "5000" || sends.Load() != 1 {
				t.Fatalf("direct RPC settlement after restart = %+v, sends = %d", proof, sends.Load())
			}
		})
	}
}

func assertReplay(t *testing.T, want, got jupiter_execution.Receipt) {
	t.Helper()
	if got.IntentID != want.IntentID || got.ReservationID != want.ReservationID || got.Signature != want.Signature ||
		got.ProviderStatus != want.ProviderStatus || !got.ClaimedAt.Equal(want.ClaimedAt) {
		t.Fatalf("replayed receipt = %+v, want same attempt as %+v", got, want)
	}
}

type executionResponse struct {
	status  int
	receipt jupiter_execution.Receipt
	err     error
}

func executeAsync(ctx context.Context, server *httptest.Server, body jupiter_execution.Request) <-chan executionResponse {
	result := make(chan executionResponse, 1)
	go func() {
		status, raw, err := requestHTTP(ctx, server, http.MethodPost, executePath, body, true)
		outcome := executionResponse{status: status, err: err}
		if err == nil {
			outcome.err = json.Unmarshal(raw, &outcome.receipt)
		}
		result <- outcome
	}()
	return result
}
