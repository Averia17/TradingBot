package trading_api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/jobs"
)

const PortfolioRefreshPath = "/v1/research/portfolio-refresh"

var (
	errRefreshInputUnavailable   = errors.New("portfolio refresh input unavailable")
	ErrRefreshNoTargets          = errors.New("portfolio refresh has no research targets")
	ErrRefreshAccountUnavailable = errors.New("portfolio refresh account unavailable")
	ErrRefreshMarketUnavailable  = errors.New("portfolio refresh market snapshot unavailable")
)

type portfolioRefreshStore interface {
	portfolioResearchHistory
	StartPortfolioRefresh(context.Context, string, string, string, *jobs.RefreshInput, time.Duration, bool) (jobs.RefreshJob, error)
	GetPortfolioRefresh(context.Context, string, string, string) (jobs.PortfolioRefreshReceipt, error)
	NextPortfolioNotification(context.Context, string, string) (jobs.PortfolioNotification, error)
	AckPortfolioNotification(context.Context, string, string, int64) error
}

// PortfolioRefreshInput is produced from the owner-published archive and
// Accounts. None of these fields are accepted from the Telegram caller.
type PortfolioRefreshInput struct {
	Portfolio             contract.Portfolio
	WatchlistRevision     int64
	MarketAsOf            time.Time
	PolicyVersion         string
	StrategyProfile       contract.ResearchStrategyProfile
	AddOnlyCashReserveBPS contract.AddOnlyCashReserveBPS
	RegistryRef           string
	DataRef               string
	DataSHA256            string
	Securities            []jobs.ReportTarget
}

type PortfolioRefresher struct {
	accountID   string
	registry    string
	archiveRoot string
	maxAge      time.Duration
	store       portfolioRefreshStore
	prepare     func(context.Context) (PortfolioRefreshInput, error)
}

type portfolioRefreshResponse struct {
	SchemaVersion string                    `json:"schema_version"`
	Status        string                    `json:"status"`
	JobID         string                    `json:"job_id"`
	Report        *portfolioResearchReport  `json:"report,omitempty"`
	Details       *portfolioResearchDetails `json:"details,omitempty"`
	Stage         string                    `json:"stage,omitempty"`
	StopReason    string                    `json:"stop_reason,omitempty"`
}

func NewPortfolioRefresher(accountID, registry, archiveRoot string, maxAge time.Duration, store portfolioRefreshStore,
	prepare func(context.Context) (PortfolioRefreshInput, error)) (*PortfolioRefresher, error) {
	if !jobUUID.MatchString(accountID) || !sha256Hex.MatchString(registry) ||
		maxAge <= 0 || store == nil || prepare == nil {
		return nil, errors.New("invalid portfolio research refresh configuration")
	}
	return &PortfolioRefresher{accountID, registry, archiveRoot, maxAge, store, prepare}, nil
}

func (h *PortfolioRefresher) Handler(token string) (http.Handler, error) {
	if !sha256Hex.MatchString(token) {
		return nil, errors.New("invalid Telegram research refresh token")
	}
	authorization := []byte("Bearer " + token)
	slots := make(chan struct{}, 2)
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+PortfolioRefreshPath, func(w http.ResponseWriter, r *http.Request) {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeError(w, http.StatusServiceUnavailable, "report_busy")
			return
		}
		h.start(w, r)
	})
	mux.HandleFunc("GET "+PortfolioRefreshPath+"/{id}", h.status)
	mux.HandleFunc("GET "+portfolioNotificationsPath, h.nextNotification)
	mux.HandleFunc("POST "+portfolioNotificationsPath+"/{event}/ack", h.ackNotification)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare(authorization, []byte(r.Header.Get("Authorization"))) != 1 {
			writeError(w, http.StatusUnauthorized, "refresh_unauthorized")
			return
		}
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			writeError(w, http.StatusBadRequest, "invalid_refresh_query")
			return
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func (h *PortfolioRefresher) start(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	body, ok := readJSONBody(w, r)
	if !ok {
		return
	}
	var request struct {
		ID string `json:"request_id"`
	}
	if contract.Decode(body, contract.PortfolioRefreshRequest, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid_refresh_request")
		return
	}
	job, err := h.startRefresh(r.Context(), request.ID, false)
	if err != nil {
		writePortfolioRefreshError(w, err)
		return
	}
	status := http.StatusOK
	if job.Status == "queued" || job.Status == "leased" {
		status = http.StatusAccepted
	}
	w.Header().Set("Location", PortfolioRefreshPath+"/"+job.JobID)
	writeJSON(w, status, portfolioRefreshResponse{SchemaVersion: "1.0", Status: job.Status, JobID: job.JobID})
}

// StartScheduled waits to bind an hourly request if the active snapshot is close to expiry.
func (h *PortfolioRefresher) StartScheduled(ctx context.Context, requestID string) (jobs.RefreshJob, error) {
	return h.startRefresh(ctx, requestID, true)
}

func (h *PortfolioRefresher) startRefresh(ctx context.Context, requestID string, scheduled bool) (jobs.RefreshJob, error) {
	ctx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()
	job, err := h.store.StartPortfolioRefresh(ctx, h.accountID, h.registry, requestID, nil, h.maxAge, scheduled)
	if !errors.Is(err, jobs.ErrNotFound) {
		return job, err
	}
	prepared, err := h.prepare(ctx)
	if err != nil {
		return jobs.RefreshJob{}, fmt.Errorf("%w: %w", errRefreshInputUnavailable, err)
	}
	input, err := buildPortfolioRefreshJob(h.registry, prepared)
	if err != nil {
		return jobs.RefreshJob{}, fmt.Errorf("%w: %w", errRefreshInputUnavailable, err)
	}
	return h.store.StartPortfolioRefresh(ctx, h.accountID, h.registry, requestID, &input, h.maxAge, scheduled)
}

func writePortfolioRefreshError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, jobs.ErrWatchlistRefreshPending):
		writeError(w, http.StatusConflict, "watchlist_refresh_pending")
	case errors.Is(err, jobs.ErrConflict):
		writeError(w, http.StatusConflict, "refresh_conflict")
	case errors.Is(err, ErrRefreshNoTargets):
		writeProblem(w, http.StatusUnprocessableEntity, "research_input_unavailable", "research_no_targets")
	case errors.Is(err, ErrRefreshAccountUnavailable):
		writeProblem(w, http.StatusServiceUnavailable, "research_input_unavailable", "research_account_unavailable")
	case errors.Is(err, ErrRefreshMarketUnavailable):
		writeProblem(w, http.StatusServiceUnavailable, "research_input_unavailable", "research_market_unavailable")
	case errors.Is(err, jobs.ErrAdmissionDeadline):
		writeProblem(w, http.StatusServiceUnavailable, "research_input_unavailable", "research_admission_stale")
	case errors.Is(err, errRefreshInputUnavailable):
		slog.Warn("portfolio refresh input unavailable", "error", err)
		writeError(w, http.StatusServiceUnavailable, "research_input_unavailable")
	default:
		slog.Warn("portfolio refresh could not be queued", "error", err)
		writeError(w, http.StatusServiceUnavailable, "storage_unavailable")
	}
}

func buildPortfolioRefreshJob(registry string, prepared PortfolioRefreshInput) (jobs.RefreshInput, error) {
	snapshot, err := json.Marshal(prepared.Portfolio)
	if err != nil {
		return jobs.RefreshInput{}, err
	}
	var random [16]byte
	rand.Read(random[:])
	random[6] = (random[6] & 0x0f) | 0x40
	random[8] = (random[8] & 0x3f) | 0x80
	id := fmt.Sprintf("%x-%x-%x-%x-%x", random[:4], random[4:6], random[6:8], random[8:10], random[10:])
	request := jobRequest{
		ID: id, Version: providerJobSchemaVersion, AnalysisMode: jobs.ProviderAnalysisMode,
		Portfolio: snapshot, PolicyVersion: prepared.PolicyVersion, StrategyProfile: prepared.StrategyProfile,
		AddOnlyCashReserveBPS: prepared.AddOnlyCashReserveBPS,
		DataManifest:          manifest{Ref: prepared.DataRef, SHA256: prepared.DataSHA256},
		IdentityRegistry:      &manifest{Ref: prepared.RegistryRef, SHA256: registry},
	}
	for _, target := range prepared.Securities {
		request.RequestedSymbols = append(request.RequestedSymbols, target.Symbol)
		request.SecurityBindings = append(request.SecurityBindings, securityBinding{Symbol: target.Symbol, SecurityID: target.SecurityID})
	}
	payload, err := json.Marshal(request)
	if err != nil {
		return jobs.RefreshInput{}, err
	}
	if len(request.RequestedSymbols) > jobs.MaxPortfolioResearchTargets || !fs.ValidPath(prepared.DataRef) ||
		prepared.MarketAsOf.IsZero() || prepared.MarketAsOf.After(prepared.Portfolio.AsOf) ||
		!CheckArchivedIdentityRequest(jobs.Job{ID: id, Request: payload}, registry) {
		return jobs.RefreshInput{}, errors.New("invalid prepared refresh job")
	}
	return jobs.RefreshInput{CreateJob: jobs.CreateJob{ID: id, Request: payload,
		SnapshotID: prepared.Portfolio.ID, Snapshot: snapshot}, MarketAsOf: prepared.MarketAsOf,
		WatchlistRevision: prepared.WatchlistRevision}, nil
}

func (h *PortfolioRefresher) status(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if r.Method != http.MethodGet || !jobUUID.MatchString(id) {
		writeError(w, http.StatusBadRequest, "invalid_refresh_job")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), jobStoreTimeout)
	defer cancel()
	receipt, err := h.store.GetPortfolioRefresh(ctx, h.accountID, h.registry, id)
	if errors.Is(err, jobs.ErrNotFound) {
		writeError(w, http.StatusNotFound, "refresh_job_not_found")
		return
	}
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "storage_unavailable")
		return
	}
	job := receipt.Job
	response := portfolioRefreshResponse{SchemaVersion: "1.0", Status: job.Status, JobID: job.ID}
	if r.Header.Get(portfolioResearchStopReasonHeader) == "1" {
		response.StopReason = receipt.StopReason
	}
	if job.Status == "leased" && r.Header.Get(portfolioResearchDetailsHeader) == "1" {
		response.Details = researchDetails(job.Request, receipt.StartedAt, receipt.SnapshotAt, receipt.MarketAsOf)
		response.Stage = receipt.Stage
	}
	if job.Status == "completed" {
		views := requestedReportViews(r.Header)
		views.loadPrevious(ctx, h.store, h.accountID, h.registry, job.ID)
		report, err := renderPortfolioRefresh(job, receipt.Result, receipt.MarketAsOf, h.archiveRoot, views)
		if err != nil {
			slog.Warn("portfolio refresh result unavailable", "job_id", job.ID, "error", err)
			writeError(w, http.StatusServiceUnavailable, "report_unavailable")
			return
		}
		response.Report = &report
	}
	raw, err := encodePortfolioRefreshJSON(response)
	if err != nil || len(raw) > maxPortfolioReportBytes {
		writeError(w, http.StatusServiceUnavailable, "report_unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
}

func renderPortfolioRefresh(job jobs.Job, result jobs.Result, marketAsOf time.Time, archiveRoot string, views portfolioReportViews) (portfolioResearchReport, error) {
	var request jobRequest
	if contract.Decode(job.Request, contract.ResearchProviderJob, &request) != nil {
		return portfolioResearchReport{}, errors.New("invalid stored refresh request")
	}
	return renderResearchJobReport(job, request, result, marketAsOf, "Снимок PAPER-портфеля", archiveRoot, views, false)
}

func renderResearchJobReport(job jobs.Job, request jobRequest, result jobs.Result, marketAsOf time.Time, overviewTitle, archiveRoot string, views portfolioReportViews, jupiterReport bool) (portfolioResearchReport, error) {
	document, err := decodeArchivedResearchResult(job, result)
	metadata, ok := document.Metadata.(workerResultMetadata)
	if err != nil || !ok || document.SchemaVersion != providerResultVersion {
		return portfolioResearchReport{}, errors.New("invalid refresh result")
	}
	portfolio, err := contract.ParsePortfolio(request.Portfolio)
	if err != nil {
		return portfolioResearchReport{}, err
	}
	var overview strings.Builder
	fmt.Fprintf(&overview, "Снимок счёта на %s\n", portfolio.AsOf.UTC().Format(time.RFC3339))
	if !marketAsOf.IsZero() {
		fmt.Fprintf(&overview, "Последние ценовые бары по всем бумагам не старше %s\n", marketAsOf.UTC().Format(time.RFC3339))
	}
	fmt.Fprintf(&overview, "Кэш %s USD, в резерве %s USD\n", portfolio.Cash, portfolio.Reserved)
	if len(portfolio.Positions) == 0 {
		overview.WriteString("Открытых позиций нет.\n")
	}
	for _, position := range portfolio.Positions {
		fmt.Fprintf(&overview, "%s • позиция %s · оценка единицы %s USD\n", position.Symbol, position.Quantity, position.Mark)
	}
	fmt.Fprintf(&overview, "\nБумаги в анализе\n%s", strings.Join(request.RequestedSymbols, ", "))
	analysis := archivedPortfolioResearch{resultDocument: document, metadata: metadata, completedAt: result.CompletedAt}
	decisions := analysis.portfolioSection()
	decisions.Title = "Решения по этому анализу"
	brief := portfolioBrief(analysis.checkedBatch.Intents, readArchivedBrief(archiveRoot, job.ID, result.Payload), !jupiterReport)
	sections := []researchSection{brief, {Title: overviewTitle, Text: overview.String()}, decisions}
	for _, symbol := range request.RequestedSymbols {
		sections = append(sections, analysis.securitySections(symbol, views)...)
	}
	if views.details && (jupiterReport || !marketAsOf.IsZero()) {
		sections = append(sections, views.changesSection(document))
	}
	asOf := portfolio.AsOf.UTC()
	report := portfolioResearchReport{SchemaVersion: portfolioReportVersion, Status: "ready", AsOf: &asOf, Sections: sections}
	raw, err := encodePortfolioRefreshJSON(report)
	if err != nil {
		return portfolioResearchReport{}, err
	}
	digest := sha256.Sum256(raw)
	report.ReportID = hex.EncodeToString(digest[:])
	return report, nil
}

func encodePortfolioRefreshJSON(value any) ([]byte, error) {
	var raw bytes.Buffer
	encoder := json.NewEncoder(&raw)
	encoder.SetEscapeHTML(false)
	err := encoder.Encode(value)
	return raw.Bytes(), err
}
