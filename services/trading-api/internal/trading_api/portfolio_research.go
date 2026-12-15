package trading_api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	_ "time/tzdata"

	"tradingbot/trading-api/internal/accounts"
	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/jobs"
)

const (
	PortfolioResearchPath   = "/v1/research/portfolio-report"
	portfolioReportVersion  = "1.0"
	maxPortfolioReportBytes = 8 << 20
)

type portfolioResearchStore interface {
	portfolioResearchHistory
	ReadPortfolioResearch(context.Context, string, string, []jobs.ReportTarget) (jobs.PortfolioResearch, error)
	PortfolioWatchlist(context.Context, string) (jobs.Watchlist, error)
}

type reportAccountReader interface {
	GetAccount(context.Context, string) (accounts.Account, error)
}

type portfolioResearchReport struct {
	SchemaVersion string            `json:"schema_version"`
	Status        string            `json:"status"`
	ReportID      string            `json:"report_id,omitempty"`
	AsOf          *time.Time        `json:"as_of,omitempty"`
	Sections      []researchSection `json:"sections,omitempty"`
}

type researchSection struct {
	Title      string              `json:"title"`
	Text       string              `json:"text"`
	PriceChart *researchPriceChart `json:"price_chart,omitempty"`
}

// NewPortfolioResearchHandler exposes only the configured PAPER account and
// watchlist. The caller cannot supply an account, change the universe or run jobs.
func NewPortfolioResearchHandler(accountID, registrySHA, archiveRoot string, store portfolioResearchStore,
	ledger reportAccountReader) (http.Handler, error) {
	if !jobUUID.MatchString(accountID) || !sha256Hex.MatchString(registrySHA) || store == nil || ledger == nil {
		return nil, errors.New("Telegram research requires a paper account UUID, pinned identity registry, jobs storage and Accounts")
	}
	slots := make(chan struct{}, 2)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed")
			return
		}
		if r.URL.RawQuery != "" {
			writeError(w, http.StatusBadRequest, "invalid_report_query")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeError(w, http.StatusServiceUnavailable, "report_busy")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		if err := servePortfolioResearch(ctx, w, accountID, registrySHA, archiveRoot, store, ledger, requestedReportViews(r.Header)); err != nil {
			slog.Warn("portfolio research report unavailable", "error", err)
			writeError(w, http.StatusServiceUnavailable, "report_unavailable")
		}
	}), nil
}

func ParsePortfolioResearchWatchlist(watchlist string) ([]jobs.WatchSecurity, error) {
	if strings.TrimSpace(watchlist) == "" {
		return nil, nil
	}
	entries := strings.Split(watchlist, ",")
	if len(entries) > jobs.MaxPortfolioResearchTargets {
		return nil, errors.New("Telegram research watchlist exceeds its size limit")
	}
	targets := make([]jobs.WatchSecurity, 0, len(entries))
	symbols := make([]string, 0, len(entries))
	ids := make(map[string]bool, len(entries))
	for _, entry := range entries {
		symbol, securityID, found := strings.Cut(strings.TrimSpace(entry), "=")
		if !found || !policyVersion.MatchString(securityID) || ids[securityID] {
			return nil, errors.New("Telegram research watchlist must contain unique SYMBOL=security-id pairs")
		}
		ids[securityID] = true
		symbols = append(symbols, symbol)
		targets = append(targets, jobs.WatchSecurity{Symbol: symbol, SecurityID: securityID})
	}
	if contract.CheckSymbols(symbols) != nil {
		return nil, errors.New("Telegram research watchlist symbols must be valid and unique")
	}
	return targets, nil
}

func servePortfolioResearch(ctx context.Context, w http.ResponseWriter, accountID, registrySHA, archiveRoot string,
	store portfolioResearchStore, ledger reportAccountReader, views portfolioReportViews) error {
	watch, err := store.PortfolioWatchlist(ctx, accountID)
	if err != nil {
		return err
	}
	account, err := ledger.GetAccount(ctx, accountID)
	if err != nil || account.ID != accountID {
		return errors.New("could not read configured paper account")
	}
	if len(account.Positions)+len(watch.Securities) > jobs.MaxPortfolioResearchTargets {
		return errors.New("paper positions and watchlist exceed report size limit")
	}
	targets := make([]jobs.ReportTarget, 0, len(account.Positions)+len(watch.Securities))
	for _, position := range account.Positions {
		targets = append(targets, jobs.ReportTarget{InstrumentID: position.ID, RegistryVersion: position.RegistryVersion, Decimals: position.Decimals})
	}
	for _, entry := range watch.Securities {
		targets = append(targets, jobs.ReportTarget{Symbol: entry.Symbol, SecurityID: entry.SecurityID})
	}
	saved, err := store.ReadPortfolioResearch(ctx, accountID, registrySHA, targets)
	if err != nil || len(saved.ByTarget) != len(targets) {
		return errors.New("could not read archived portfolio research")
	}
	report := portfolioResearchReport{SchemaVersion: portfolioReportVersion, Status: "not_available"}
	if saved.Latest == nil && saved.LatestRefresh == nil {
		writeJSON(w, http.StatusOK, report)
		return nil
	}
	var latest archivedPortfolioResearch
	if saved.Latest != nil {
		latest, err = parseArchivedPortfolioResearch(account.ID, registrySHA, saved.Latest)
		if err != nil {
			return err
		}
	}
	if refresh := saved.LatestRefresh; refresh != nil && (saved.Latest == nil || refreshIsNewer(refresh, latest, saved.Latest.Job.ID)) {
		if !CheckArchivedIdentityRequest(refresh.Job, registrySHA) {
			return errors.New("archived refresh identity mismatch")
		}
		views.loadPrevious(ctx, store, accountID, registrySHA, refresh.Job.ID)
		report, err = renderPortfolioRefresh(refresh.Job, refresh.Result, refresh.MarketAsOf, archiveRoot, views)
		if err != nil {
			return err
		}
		if report.AsOf == nil || !report.AsOf.Equal(refresh.SnapshotAt) {
			return errors.New("archived refresh report snapshot mismatch")
		}
	} else {
		views.loadPrevious(ctx, store, accountID, registrySHA, saved.Latest.Job.ID)
		report, err = buildPortfolioResearchReport(account, registrySHA, archiveRoot, targets, saved, latest, views)
		if err != nil {
			return err
		}
		raw, err := json.Marshal(report)
		if err != nil {
			return err
		}
		hash := sha256.Sum256(raw)
		report.ReportID = hex.EncodeToString(hash[:])
	}
	raw, err := encodePortfolioRefreshJSON(report)
	if err != nil || len(raw) > maxPortfolioReportBytes {
		return errors.New("serialized portfolio research exceeds report limit")
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(raw)
	return nil
}

func refreshIsNewer(refresh *jobs.PortfolioRefreshReceipt, legacy archivedPortfolioResearch, legacyID string) bool {
	if !refresh.SnapshotAt.Equal(legacy.checkedBatch.AsOf) {
		return refresh.SnapshotAt.After(legacy.checkedBatch.AsOf)
	}
	if !refresh.Result.CompletedAt.Equal(legacy.completedAt) {
		return refresh.Result.CompletedAt.After(legacy.completedAt)
	}
	return refresh.Job.ID > legacyID
}

type archivedResearchBinding struct {
	securityBinding
	Instrument accounts.Instrument `json:"instrument"`
}

type archivedPortfolioResearch struct {
	resultDocument
	metadata    workerResultMetadata
	bindings    []archivedResearchBinding
	completedAt time.Time
}

func parseArchivedPortfolioResearch(accountID, registrySHA string, receipt *jobs.CompletedPaperResearch) (archivedPortfolioResearch, error) {
	if receipt.Dispatch == nil || receipt.Dispatch.JobID != receipt.Job.ID || receipt.Dispatch.AccountID != accountID {
		return archivedPortfolioResearch{}, errors.New("archived research account mismatch")
	}
	document, err := decodeArchivedResearchResult(receipt.Job, receipt.Result)
	metadata, ok := document.Metadata.(workerResultMetadata)
	if err != nil || !ok || document.SchemaVersion != providerResultVersion || metadata.Provenance.IdentityRegistry == nil {
		return archivedPortfolioResearch{}, errors.New("archived provider research is invalid")
	}
	var dispatch struct {
		JobID    string `json:"job_id"`
		Snapshot struct {
			AccountID string `json:"account_id"`
		} `json:"snapshot_context"`
		Identity struct {
			Registry manifest                  `json:"identity_registry"`
			Bindings []archivedResearchBinding `json:"security_bindings"`
		} `json:"identity_binding"`
	}
	if json.Unmarshal(receipt.Dispatch.Request, &dispatch) != nil || dispatch.JobID != receipt.Job.ID ||
		dispatch.Snapshot.AccountID != accountID ||
		dispatch.Identity.Registry != *metadata.Provenance.IdentityRegistry || dispatch.Identity.Registry.SHA256 != registrySHA ||
		len(dispatch.Identity.Bindings) != len(metadata.Provenance.SecurityBindings) {
		return archivedPortfolioResearch{}, errors.New("archived research identity mismatch")
	}
	for i, binding := range dispatch.Identity.Bindings {
		if binding.securityBinding != metadata.Provenance.SecurityBindings[i] {
			return archivedPortfolioResearch{}, errors.New("archived research security mismatch")
		}
	}
	return archivedPortfolioResearch{document, metadata, dispatch.Identity.Bindings, receipt.Result.CompletedAt}, nil
}

func buildPortfolioResearchReport(account accounts.Account, registrySHA, archiveRoot string, targets []jobs.ReportTarget,
	saved jobs.PortfolioResearch, latest archivedPortfolioResearch, views portfolioReportViews) (portfolioResearchReport, error) {
	sections := make([]researchSection, 3, 3+4*len(targets))
	var overview strings.Builder
	fmt.Fprintf(&overview, "Версия счёта %d\nКэш %s USD, в резерве %s USD\n", account.Version, account.CashUSD, account.ReservedCashUSD)
	if len(account.Positions) == 0 {
		overview.WriteString("Открытых позиций нет.\n")
	}
	overview.WriteString("\nПокрытие позиций и списка наблюдения\n")
	parsed := map[string]archivedPortfolioResearch{saved.Latest.Job.ID: latest}
	added := make(map[[2]string]bool)
	for i, target := range targets {
		receipt := saved.ByTarget[i]
		label := target.Symbol + " • наблюдение"
		if i < len(account.Positions) {
			position := account.Positions[i]
			label = fmt.Sprintf("%s • позиция %s", position.ID, displayResearchQuantity(position.QuantityRaw, position.Decimals))
		}
		if receipt == nil {
			fmt.Fprintln(&overview, label+" — нет сохранённого анализа")
			continue
		}
		archive, exists := parsed[receipt.Job.ID]
		if !exists {
			var err error
			archive, err = parseArchivedPortfolioResearch(account.ID, registrySHA, receipt)
			if err != nil {
				return portfolioResearchReport{}, err
			}
			parsed[receipt.Job.ID] = archive
		}
		symbol := archive.symbolFor(target)
		if symbol == "" {
			return portfolioResearchReport{}, errors.New("archived research does not cover selected target")
		}
		fmt.Fprintf(&overview, "%s — %s, данные на %s\n", label, symbol, archive.checkedBatch.AsOf.UTC().Format(time.RFC3339))
		key := [2]string{receipt.Job.ID, symbol}
		if !added[key] {
			sections = append(sections, archive.securitySections(symbol, views)...)
			added[key] = true
		}
	}
	sections[0] = portfolioBrief(latest.checkedBatch.Intents,
		readArchivedBrief(archiveRoot, saved.Latest.Job.ID, saved.Latest.Result.Payload))
	sections[1] = researchSection{Title: "Портфель PAPER", Text: strings.TrimSpace(overview.String())}
	sections[2] = latest.portfolioSection()
	if views.details {
		sections = append(sections, views.changesSection(latest.resultDocument))
	}
	asOf := latest.checkedBatch.AsOf.UTC()
	return portfolioResearchReport{SchemaVersion: portfolioReportVersion, Status: "ready", AsOf: &asOf, Sections: sections}, nil
}

func (a archivedPortfolioResearch) symbolFor(target jobs.ReportTarget) string {
	var symbol string
	for _, binding := range a.bindings {
		if (target.InstrumentID != "" && binding.Instrument == (accounts.Instrument{
			ID: target.InstrumentID, RegistryVersion: target.RegistryVersion, Decimals: target.Decimals,
		})) || (target.Symbol != "" && binding.Symbol == target.Symbol && binding.SecurityID == target.SecurityID) {
			if symbol != "" {
				return ""
			}
			symbol = binding.Symbol
		}
	}
	return symbol
}

func (a archivedPortfolioResearch) header() string {
	provenance := a.metadata.Provenance
	return fmt.Sprintf("Архивные данные на %s\nЗавершено %s\nTradingAgents %s · %s / %s\nСрок действия решения до %s\n",
		a.checkedBatch.AsOf.UTC().Format(time.RFC3339), a.completedAt.UTC().Format(time.RFC3339), provenance.UpstreamVersion,
		provenance.ModelProvider, provenance.ModelID, a.checkedBatch.Expires.UTC().Format(time.RFC3339))
}

func (a archivedPortfolioResearch) portfolioSection() researchSection {
	var summary strings.Builder
	summary.WriteString(a.header())
	summary.WriteString("\nРешения по бумагам этого снимка\n")
	for _, intent := range a.checkedBatch.Intents {
		fmt.Fprintf(&summary, "%s • %s • %s USD\n", intent.Symbol, intent.Action, intent.Notional)
	}
	if risk := a.metadata.PortfolioTradeRisk; risk != nil && risk.Status != "no_proposed_trade" {
		summary.WriteString("\nИсторический риск до и после предложенных сделок\n")
		switch risk.Status {
		case "available":
			fmt.Fprintf(&summary, "%s — %s, %d наблюдений доходности\n", risk.FromDate, risk.ToDate, risk.Returns)
			fmt.Fprintf(&summary, "Годовая волатильность %.2f%% → %.2f%%\nМаксимальная просадка %.2f%% → %.2f%%\n",
				risk.Before.Volatility, risk.After.Volatility, risk.Before.Drawdown, risk.After.Drawdown)
			summary.WriteString("Модель постоянных весов, без комиссий и проскальзывания.\n")
		case "missing_position_history":
			fmt.Fprintf(&summary, "Нет подходящей истории для %s.\n", strings.Join(risk.Symbols, ", "))
		case "insufficient_shared_history":
			summary.WriteString("Мало совместных торговых сессий для сравнения.\n")
		}
	}
	return researchSection{Title: "Последний портфельный анализ", Text: strings.TrimSpace(summary.String())}
}

func (a archivedPortfolioResearch) securitySections(symbol string, views portfolioReportViews) []researchSection {
	sections := make([]researchSection, 0, 6)
	for _, intent := range a.checkedBatch.Intents {
		if intent.Symbol != symbol {
			continue
		}
		var details strings.Builder
		details.WriteString(a.header())
		fmt.Fprintf(&details, "\n%s · %s USD\nГоризонт %d–%d ч\n", intent.Action, intent.Notional, intent.Horizon.Min, intent.Horizon.Max)
		if intent.Confidence != nil {
			fmt.Fprintf(&details, "Уверенность модели %g\n", *intent.Confidence)
		}
		if intent.Expected != nil {
			fmt.Fprintf(&details, "Прогноз модели %g%%\n", *intent.Expected)
		}
		details.WriteString(earningsReportLine(a.Reports[symbol]["market_report"], a.checkedBatch.AsOf))
		fmt.Fprintf(&details, "\nТезис\n• %s", strings.Join(intent.Thesis, "\n• "))
		if !views.details {
			fmt.Fprintf(&details, "\n\nУсловия отмены тезиса\n• %s", strings.Join(intent.Invalidation, "\n• "))
		}
		sections = append(sections, researchSection{Title: symbol + " • Решение TradingAgents", Text: details.String()})
		if views.details {
			sections = append(sections, researchReviewSection(intent))
		}
		if views.sources {
			sections = append(sections, a.decisionSources(intent))
		}
		break
	}
	for _, section := range researchEvidenceSections {
		raw := a.Reports[symbol][section.field]
		item := researchSection{Title: symbol + " • " + section.title,
			Text: "Архивные данные на " + a.checkedBatch.AsOf.UTC().Format(time.RFC3339) + "\n\n" + raw}
		if views.charts && section.field == "market_report" {
			item.PriceChart = archivedPriceChart(raw, symbol, a.checkedBatch.AsOf, a.completedAt)
		}
		sections = append(sections, item)
	}
	return sections
}

func earningsReportLine(raw string, asOf time.Time) string {
	var market struct {
		Records []struct {
			Provider string `json:"provider"`
			RecordID string `json:"record_id"`
			Payload  struct {
				Earnings struct {
					Status string   `json:"status"`
					Dates  []string `json:"dates"`
				} `json:"earnings_calendar"`
			} `json:"payload"`
		} `json:"records"`
	}
	if json.Unmarshal([]byte(raw), &market) != nil {
		return ""
	}
	sessionDate := asOf.UTC().Format(time.DateOnly)
	if eastern, err := time.LoadLocation("America/New_York"); err == nil {
		sessionDate = asOf.In(eastern).Format(time.DateOnly)
	}
	for _, record := range market.Records {
		calendar := record.Payload.Earnings
		if record.Provider != "yahoo-finance" || record.RecordID != "completed-daily-technical" ||
			calendar.Status != "provider_estimate" || len(calendar.Dates) < 1 || len(calendar.Dates) > 2 {
			continue
		}
		valid := true
		for i, day := range calendar.Dates {
			if _, err := time.Parse(time.DateOnly, day); err != nil || i > 0 && day <= calendar.Dates[i-1] {
				valid = false
			}
		}
		if valid && calendar.Dates[len(calendar.Dates)-1] >= sessionDate {
			return fmt.Sprintf("Ожидаемая отчётность Yahoo: %s. Время публикации неизвестно.\n",
				strings.Join(calendar.Dates, " — "))
		}
	}
	return ""
}

func displayResearchQuantity(raw string, decimals int) string {
	if decimals <= 0 {
		return raw
	}
	if len(raw) <= decimals {
		raw = strings.Repeat("0", decimals+1-len(raw)) + raw
	}
	point := len(raw) - decimals
	return strings.TrimRight(strings.TrimRight(raw[:point]+"."+raw[point:], "0"), ".")
}
