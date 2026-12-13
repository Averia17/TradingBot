package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"
)

func HTTPHandler(store *Store, accountID string, policy Policy, streamReady func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := store.Ready(ctx); err != nil || (streamReady != nil && !streamReady()) {
			http.Error(w, "analytics unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		checks := map[string]string{"analytics_db": "ok", "account_stream": "ok"}
		if store.Ready(ctx) != nil {
			checks["analytics_db"] = "database_unavailable"
		}
		if streamReady == nil || !streamReady() {
			checks["account_stream"] = "stream_not_ready"
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if checks["analytics_db"] != "ok" || checks["account_stream"] != "ok" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"checks": checks})
	})
	mux.HandleFunc("GET /v1/portfolio", func(w http.ResponseWriter, r *http.Request) {
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			writePortfolioProblem(w, http.StatusBadRequest, "invalid_report_query", "validation",
				"The report query is malformed.", "Supply at most one period parameter using 7d, 30d or all.")
			return
		}
		period := "30d"
		if len(query) != 0 {
			if values := query["period"]; len(query) != 1 || len(values) != 1 || !validPeriod(values[0]) {
				writePortfolioProblem(w, http.StatusBadRequest, "invalid_report_period", "validation",
					"The report query has an invalid or repeated parameter.", "Use only period with one value of 7d, 30d or all.")
				return
			}
			period = query.Get("period")
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		input, err := store.loadReport(ctx, accountID, policy.BenchmarkID)
		if err != nil {
			reportUnavailable(w, err, "portfolio_storage_unavailable")
			return
		}
		if streamReady != nil && !streamReady() {
			input.streamUnavailable = true
		}
		report, err := buildReport(input, policy, period)
		if err != nil {
			reportUnavailable(w, err, "portfolio_projection_failed")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if err := json.NewEncoder(w).Encode(report); err != nil {
			slog.Debug("portfolio report response interrupted")
		}
	})
	return mux
}

func reportUnavailable(w http.ResponseWriter, err error, code string) {
	if errors.Is(err, ErrNoAccount) {
		writePortfolioProblem(w, http.StatusServiceUnavailable, "portfolio_history_missing", "precondition",
			"Portfolio Analytics has no account history for the configured PAPER account.", "Verify the account and check the Accounts event stream.")
		return
	}
	slog.Warn("portfolio report unavailable", "code", code, "error_type", errorType(err))
	if code == "portfolio_storage_unavailable" {
		writePortfolioProblem(w, http.StatusServiceUnavailable, code, "dependency",
			"Portfolio Analytics could not read the account projection.", "Check the Analytics database and /readyz.")
		return
	}
	writePortfolioProblem(w, http.StatusServiceUnavailable, code, "server",
		"Portfolio Analytics could not calculate the report from the saved projection.", "Check the Analytics logs and the projection for this account.")
}

func writePortfolioProblem(w http.ResponseWriter, status int, code, category, detail, action string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Code     string `json:"error"`
		Category string `json:"category"`
		Detail   string `json:"detail"`
		Action   string `json:"action"`
	}{code, category, detail, action})
}

func errorType(err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return "storage_or_projection"
	}
}
