package tests

import (
	"net/http"
	"testing"

	"tradingbot/trading-api/internal/trading_api"
)

func TestPortfolioRefresh(t *testing.T) {
	api := startPortfolioRefresh(t)
	const path = trading_api.PortfolioRefreshPath

	t.Run("invalid_request_id", func(t *testing.T) {
		reply := api.request(t, http.MethodPost, path, object{"request_id": ""}, 400)
		requireError(t, reply, "invalid_refresh_request")
	})
	t.Run("success", func(t *testing.T) {
		reply := api.request(t, http.MethodPost, path, object{"request_id": testID(90)}, 202)
		id := decode[struct {
			JobID string `json:"job_id"`
		}](t, reply.body).JobID
		job := decode[struct{ Status string }](t, api.request(t, http.MethodGet, path+"/"+id, nil, 200).body)
		if job.Status != "queued" {
			t.Fatalf("refresh status = %q, want queued", job.Status)
		}
	})
}
