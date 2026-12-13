package tests

import (
	"net/http"
	"testing"
	"time"

	"tradingbot/trading-api/internal/trading_api"
)

func TestResearchErrorResponse_InvalidMediaType(t *testing.T) {
	api := startHTTP(t, trading_api.NewHandler(time.Minute, time.Now, nil), "")
	reply, err := api.do(t.Context(), http.MethodPost, "/v1/research/validate", "text/plain", nil)
	if err != nil {
		t.Fatal(err)
	}
	if reply.status != http.StatusUnsupportedMediaType {
		t.Fatalf("status = %d, want 415", reply.status)
	}
	requireError(t, reply, "unsupported_content_type")
	failure := decode[struct {
		Category string `json:"category"`
		Detail   string `json:"detail"`
		Action   string `json:"action"`
	}](t, reply.body)
	if failure.Category != "validation" || failure.Detail == "" || failure.Action != "Send the request with Content-Type: application/json." {
		t.Fatalf("unexpected error response: %s", reply.body)
	}
}
