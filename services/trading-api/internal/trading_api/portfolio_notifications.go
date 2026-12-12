package trading_api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"tradingbot/trading-api/internal/jobs"
)

const portfolioNotificationsPath = PortfolioRefreshPath + "/notifications"

func (h *PortfolioRefresher) nextNotification(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), jobStoreTimeout)
	defer cancel()
	event, err := h.store.NextPortfolioNotification(ctx, h.accountID, h.registry)
	switch {
	case errors.Is(err, jobs.ErrNotFound):
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	case err != nil:
		slog.Warn("portfolio research notifications unavailable", "error", err)
		writeError(w, http.StatusServiceUnavailable, "storage_unavailable")
	default:
		writeJSON(w, http.StatusOK, struct {
			Version string `json:"schema_version"`
			ID      int64  `json:"event_id"`
			JobID   string `json:"job_id"`
			Status  string `json:"status"`
		}{Version: "1.0", ID: event.ID, JobID: event.JobID, Status: event.Status})
	}
}

func (h *PortfolioRefresher) ackNotification(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("event"), 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != r.PathValue("event") || r.ContentLength != 0 {
		writeError(w, http.StatusBadRequest, "invalid_notification_ack")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), jobStoreTimeout)
	defer cancel()
	err = h.store.AckPortfolioNotification(ctx, h.accountID, h.registry, id)
	switch {
	case errors.Is(err, jobs.ErrNotFound):
		writeError(w, http.StatusNotFound, "notification_not_found")
	case err != nil:
		slog.Warn("portfolio research notification acknowledgment failed", "event_id", id, "error", err)
		writeError(w, http.StatusServiceUnavailable, "storage_unavailable")
	default:
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	}
}
