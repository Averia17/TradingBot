package trading_api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/jobs"
)

const portfolioNotificationsPath = PortfolioRefreshPath + "/notifications"
const portfolioResearchDetailsHeader = "X-TradingBot-Research-Details"
const portfolioResearchStopReasonHeader = "X-TradingBot-Research-Stop-Reason"

type portfolioResearchDetails struct {
	StartedAt             time.Time                        `json:"started_at"`
	SnapshotAt            time.Time                        `json:"snapshot_at"`
	MarketAsOf            time.Time                        `json:"market_as_of"`
	Symbols               []string                         `json:"symbols"`
	PolicyVersion         string                           `json:"policy_version"`
	StrategyProfile       contract.ResearchStrategyProfile `json:"strategy_profile,omitempty"`
	AddOnlyCashReserveBPS contract.AddOnlyCashReserveBPS   `json:"add_only_cash_reserve_bps,omitempty"`
}

func researchDetails(raw []byte, startedAt, snapshotAt, marketAsOf time.Time) *portfolioResearchDetails {
	var request jobRequest
	if startedAt.IsZero() || snapshotAt.IsZero() || marketAsOf.IsZero() || marketAsOf.After(snapshotAt) ||
		contract.Decode(raw, contract.ResearchProviderJob, &request) != nil ||
		len(request.RequestedSymbols) > jobs.MaxPortfolioResearchTargets {
		return nil
	}
	return &portfolioResearchDetails{
		StartedAt: startedAt.UTC(), SnapshotAt: snapshotAt.UTC(), MarketAsOf: marketAsOf.UTC(),
		Symbols: request.RequestedSymbols, PolicyVersion: request.PolicyVersion,
		StrategyProfile:       request.StrategyProfile,
		AddOnlyCashReserveBPS: request.AddOnlyCashReserveBPS,
	}
}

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
		var details *portfolioResearchDetails
		var stopReason string
		if r.Header.Get(portfolioResearchStopReasonHeader) == "1" {
			stopReason = event.StopReason
		}
		if r.Header.Get(portfolioResearchDetailsHeader) == "1" && event.Status == "leased" &&
			event.StartedAt != nil && event.SnapshotAt != nil && event.MarketAsOf != nil {
			details = researchDetails(event.Request, *event.StartedAt, *event.SnapshotAt, *event.MarketAsOf)
		}
		writeJSON(w, http.StatusOK, struct {
			Version    string                    `json:"schema_version"`
			ID         int64                     `json:"event_id"`
			JobID      string                    `json:"job_id"`
			Status     string                    `json:"status"`
			Details    *portfolioResearchDetails `json:"details,omitempty"`
			StopReason string                    `json:"stop_reason,omitempty"`
		}{Version: "1.0", ID: event.ID, JobID: event.JobID, Status: event.Status, Details: details, StopReason: stopReason})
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
