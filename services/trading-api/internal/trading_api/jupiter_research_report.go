package trading_api

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/jobs"
)

const JupiterResearchReportPath = "/v1/research/jupiter-reports/"

type jupiterResearchReportStore interface {
	Get(context.Context, string) (jobs.Job, error)
	GetResult(context.Context, string) (jobs.Result, error)
	PreviousJupiterPortfolioResearch(context.Context, string, string) (*jobs.CompletedResearch, error)
}

// NewJupiterResearchReportHandler exposes archived Jupiter research to the report reader.
func NewJupiterResearchReportHandler(token, registry string, store jupiterResearchReportStore) (http.Handler, error) {
	if !sha256Hex.MatchString(token) || !sha256Hex.MatchString(registry) || store == nil {
		return nil, errors.New("Jupiter research reports require a dedicated token, pinned registry and job storage")
	}
	authorization := []byte("Bearer " + token)
	slots := make(chan struct{}, 2)
	readReport := withJobID(func(w http.ResponseWriter, r *http.Request, id string) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeError(w, http.StatusServiceUnavailable, "report_busy")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := serveJupiterResearchReport(ctx, w, id, registry, store, requestedReportViews(r.Header)); err != nil {
			slog.Warn("Jupiter research report unavailable", "job_id", id, "error", err)
			writeError(w, http.StatusServiceUnavailable, "report_unavailable")
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(authorization, []byte(r.Header.Get("Authorization"))) != 1 {
			writeError(w, http.StatusUnauthorized, "report_unauthorized")
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeError(w, http.StatusBadRequest, "invalid_report_query")
			return
		}
		readReport(w, r)
	}), nil
}

func serveJupiterResearchReport(ctx context.Context, w http.ResponseWriter, id, registry string,
	store jupiterResearchReportStore, views portfolioReportViews) error {
	job, err := store.Get(ctx, id)
	if errors.Is(err, jobs.ErrNotFound) || (err == nil && job.Status != "completed") {
		writeError(w, http.StatusNotFound, "report_not_found")
		return nil
	}
	if err != nil {
		return err
	}
	var request jobRequest
	if contract.Decode(job.Request, contract.ResearchProviderJob, &request) != nil ||
		request.StrategyProfile != contract.JupiterPortfolioProfile || request.ID != id ||
		!request.hasIdentityBindings() || request.IdentityRegistry.SHA256 != registry {
		writeError(w, http.StatusNotFound, "report_not_found")
		return nil
	}
	result, err := store.GetResult(ctx, id)
	if err != nil {
		return err
	}
	if views.details {
		previous, err := store.PreviousJupiterPortfolioResearch(ctx, registry, id)
		views.usePrevious(id, previous, err)
	}
	report, err := renderResearchJobReport(job, request, result, time.Time{}, "Снимок портфеля Jupiter", "", views, true)
	if err != nil {
		return err
	}
	raw, err := encodePortfolioRefreshJSON(report)
	if err != nil || len(raw) > maxPortfolioReportBytes {
		return errors.New("serialized Jupiter research exceeds report limit")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
	return nil
}
