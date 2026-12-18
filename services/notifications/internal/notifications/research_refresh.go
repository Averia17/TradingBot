package notifications

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	researchRefreshPath     = "/v1/research/portfolio-refresh"
	researchRefreshCallback = "research:refresh"
)

var (
	researchUUID                  = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	errResearchInputUnavailable   = errors.New("current TradingAgents inputs are unavailable")
	errResearchNoTargets          = errors.New("no research targets in the watchlist or PAPER account")
	errResearchAccountUnavailable = errors.New("current PAPER account state is unavailable")
	errResearchMarketUnavailable  = errors.New("current research market data is unavailable")
	errResearchAdmissionStale     = errors.New("research input expired before admission")
	errWatchlistRefreshPending    = errors.New("TradingAgents job for a previous watchlist is active")
	errResearchJobNotFound        = errors.New("TradingAgents job not found")
	errInvalidResearchRefresh     = errors.New("TradingAgents refresh response was invalid")
)

type researchRefreshJob struct {
	SchemaVersion string                   `json:"schema_version"`
	Status        string                   `json:"status"`
	ID            string                   `json:"job_id"`
	Report        *researchReport          `json:"-"`
	Details       *researchAnalysisDetails `json:"details"`
	Stage         string                   `json:"stage"`
	StopReason    string                   `json:"stop_reason"`
}

// ConfigureResearchRefresh enables owner-initiated research before Run starts.
func (c *PortfolioCommands) ConfigureResearchRefresh(token string, receipts *DeliveryReceipts) error {
	if c.research == nil || !lowerHexDigest.MatchString(token) {
		return errors.New("Telegram research refresh requires a research origin and a 64-character lowercase hexadecimal token")
	}
	c.research.refreshToken = token
	c.research.receipts = receipts
	return nil
}

func (c *PortfolioCommands) refreshEnabled() bool {
	return c.research != nil && c.research.refreshToken != ""
}

func researchRefreshButton() telegramButton {
	return telegramButton{Text: "Запустить анализ TradingAgents", CallbackData: researchRefreshCallback, Style: "primary"}
}

func (c *PortfolioCommands) researchRequestID(event string) string {
	// UUID derived from the exact Telegram message or callback makes redelivery
	// safe even after this process has restarted.
	sum := sha256.Sum256([]byte(fmt.Sprintf("telegram-research:%s:%d:%d:%s", c.telegram.botID, c.ownerID, c.telegram.chatID, event)))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func (c *PortfolioCommands) startResearch(ctx context.Context, messageID int64, event string) error {
	job, err := c.research.requestRefresh(ctx, http.MethodPost, "", c.researchRequestID(event))
	switch {
	case errors.Is(err, errResearchNoTargets):
		return c.showScreen(ctx, messageID, "Для анализа нужна хотя бы одна бумага. Добавьте её в список наблюдения.",
			[][]telegramButton{{{Text: "Добавить бумагу", CallbackData: watchlistAvailableCallback}}})
	case errors.Is(err, errResearchAccountUnavailable):
		return c.sendResearchProblem(ctx, messageID, "TradingAgents не получил актуальное состояние счёта PAPER.")
	case errors.Is(err, errResearchMarketUnavailable):
		return c.sendResearchProblem(ctx, messageID, "Для выбранных бумаг нет актуальных данных в архиве. Проверьте публикацию рыночных данных.")
	case errors.Is(err, errResearchAdmissionStale):
		return c.showScreen(ctx, messageID, "Снимок счёта устарел при постановке задания. Повторный запуск возьмёт свежие данные.",
			[][]telegramButton{{researchRefreshButton()}})
	case errors.Is(err, errResearchInputUnavailable):
		return c.sendResearchProblem(ctx, messageID, "Актуальные данные для анализа пока недоступны. Проверьте счёт PAPER и обновление архива рыночных данных.")
	case errors.Is(err, errWatchlistRefreshPending):
		return c.showScreen(ctx, messageID, "TradingAgents ещё анализирует предыдущий список бумаг. После завершения можно запустить новый анализ.", nil)
	}
	if err != nil {
		slog.Warn("TradingAgents refresh was not confirmed", "error", err)
		return c.sendResearchProblem(ctx, messageID, "Запуск анализа пока не подтверждён. Задание могло попасть в очередь.")
	}
	if job.Status == "completed" {
		return c.sendResearchJobStatus(ctx, messageID, job.ID)
	}
	return c.sendRefreshJob(ctx, messageID, job)
}

func (c *PortfolioCommands) sendResearchProblem(ctx context.Context, messageID int64, text string) error {
	var rows [][]telegramButton
	if c.health != nil {
		rows = append(rows, []telegramButton{menuButton("Состояние системы", "health")})
	}
	return c.showScreen(ctx, messageID, text, rows)
}

func (c *researchClient) refreshRequest(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	endpoint := c.endpoint
	endpoint.Path = path
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return nil, errors.New("cannot build TradingAgents refresh request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.refreshToken)
	if method == http.MethodGet {
		req.Header.Set("X-TradingBot-Research-Details", "1")
		req.Header.Set("X-TradingBot-Research-Stop-Reason", "1")
		req.Header.Set(researchChartsHeader, "1")
		req.Header.Set(researchViewsHeader, "1")
		req.Header.Set(researchSourcesHeader, "1")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, errors.New("TradingAgents refresh transport failed")
	}
	return resp, nil
}

func (c *researchClient) requestRefresh(ctx context.Context, method, jobID, requestID string) (researchRefreshJob, error) {
	path := researchRefreshPath
	var body io.Reader
	if jobID != "" {
		path += "/" + jobID
	} else {
		body = strings.NewReader(fmt.Sprintf(`{"request_id":%q}`, requestID))
	}
	resp, err := c.refreshRequest(ctx, method, path, body)
	if err != nil {
		return researchRefreshJob{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && (method != http.MethodPost || resp.StatusCode != http.StatusAccepted) {
		var failure struct {
			Code   string `json:"error"`
			Reason string `json:"reason"`
		}
		if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusNotFound ||
			resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusUnprocessableEntity {
			raw, err := readBoundedBody(resp.Body, 4<<10)
			if err == nil && json.Unmarshal(raw, &failure) == nil {
				if resp.StatusCode == http.StatusServiceUnavailable && failure.Code == "research_input_unavailable" {
					switch failure.Reason {
					case "research_account_unavailable":
						return researchRefreshJob{}, errResearchAccountUnavailable
					case "research_market_unavailable":
						return researchRefreshJob{}, errResearchMarketUnavailable
					case "research_admission_stale":
						return researchRefreshJob{}, errResearchAdmissionStale
					}
					return researchRefreshJob{}, errResearchInputUnavailable
				}
				if resp.StatusCode == http.StatusUnprocessableEntity && failure.Code == "research_input_unavailable" &&
					failure.Reason == "research_no_targets" {
					return researchRefreshJob{}, errResearchNoTargets
				}
				if resp.StatusCode == http.StatusNotFound && failure.Code == "refresh_job_not_found" {
					return researchRefreshJob{}, errResearchJobNotFound
				}
				if resp.StatusCode == http.StatusConflict && failure.Code == "watchlist_refresh_pending" {
					return researchRefreshJob{}, errWatchlistRefreshPending
				}
			}
		}
		return researchRefreshJob{}, fmt.Errorf("TradingAgents refresh returned HTTP %d", resp.StatusCode)
	}
	limit := int64(maxResearchResponse + 1024) // Room for the job envelope.
	start := method == http.MethodPost
	if start {
		limit = 4 << 10
	}
	raw, err := readBoundedBody(resp.Body, limit)
	if err != nil {
		return researchRefreshJob{}, errors.New("TradingAgents refresh response could not be read")
	}
	var receipt struct {
		researchRefreshJob
		Report json.RawMessage `json:"report"`
	}
	if !decodeResearchJSON(raw, &receipt) || receipt.SchemaVersion != "1.0" || !researchUUID.MatchString(receipt.ID) ||
		(!start && jobID != receipt.ID) || (start && receipt.pending() != (resp.StatusCode == http.StatusAccepted)) {
		return researchRefreshJob{}, errInvalidResearchRefresh
	}
	switch receipt.Status {
	case "queued", "leased", "failed", "expired", "completed":
	default:
		return researchRefreshJob{}, errInvalidResearchRefresh
	}
	result := receipt.researchRefreshJob
	if !start && receipt.Status == "completed" {
		var report researchReport
		if !decodeResearchJSON(receipt.Report, &report) || report.Status != "ready" || !report.valid() {
			return researchRefreshJob{}, errInvalidResearchRefresh
		}
		result.Report = &report
	} else if receipt.Report != nil {
		return researchRefreshJob{}, errInvalidResearchRefresh
	}
	return result, nil
}

func (j researchRefreshJob) pending() bool {
	return j.Status == "queued" || j.Status == "leased"
}

func (c *PortfolioCommands) sendResearchJobStatus(ctx context.Context, messageID int64, jobID string) error {
	job, err := c.research.requestRefresh(ctx, http.MethodGet, jobID, "")
	if errors.Is(err, errResearchJobNotFound) {
		return c.showScreen(ctx, messageID, "Это задание TradingAgents больше недоступно.", [][]telegramButton{{researchOpenButton()}})
	}
	if err != nil {
		slog.Warn("TradingAgents refresh status unavailable", "error", err)
		return c.sendRefreshStatus(ctx, messageID, jobID, "Статус этого анализа TradingAgents сейчас недоступен.")
	}
	return c.sendRefreshJob(ctx, messageID, job)
}

func (c *PortfolioCommands) sendRefreshJob(ctx context.Context, messageID int64, job researchRefreshJob) error {
	switch job.Status {
	case "queued":
		return c.sendRefreshStatus(ctx, messageID, job.ID, "Анализ TradingAgents в очереди.")
	case "leased":
		return c.sendRefreshStatus(ctx, messageID, job.ID, job.progressMessage())
	case "failed":
		message := "Анализ TradingAgents завершился ошибкой. Причина в записи задания отсутствует."
		if job.StopReason == "research_attempts_exhausted" {
			message = "Анализ TradingAgents завершился ошибкой. Все попытки исчерпаны без подтверждённого результата."
		}
		if job.StopReason == "research_provider_bad_request" {
			message = "Провайдер отклонил запрос TradingAgents (HTTP 400). Задание завершено."
		}
		return c.sendResearchProblem(ctx, messageID, message+"\nНайдите уведомление об ошибке по ID задания.\n\nЗадание — "+job.ID)
	case "expired":
		message := "Истёк срок выполнения анализа TradingAgents."
		if job.StopReason == "research_snapshot_expired" {
			message = "Истёк срок актуальности снимка портфеля для анализа TradingAgents."
		}
		return c.showScreen(ctx, messageID, message+"\n\nЗадание — "+job.ID, [][]telegramButton{{researchRefreshButton()}})
	case "completed":
		return c.sendResearchPage(ctx, messageID, 0, c.cacheResearch(*job.Report, job.ID))
	default:
		return errors.New("unknown TradingAgents job status")
	}
}

func (j researchRefreshJob) progressMessage() string {
	message := "TradingAgents выполняет анализ."
	switch j.Stage {
	case "preparing_inputs":
		message = "TradingAgents готовит данные для запроса к модели."
	case "awaiting_provider":
		message = "Вызов модели разрешён. Ожидается ответ."
	case "provider_finished":
		message = "Вызов модели завершён. Ожидается итог анализа."
	case "lease_expired":
		message = "Время обработки этой попытки истекло. Ожидается обновление статуса задания."
	}
	if d := j.Details; d != nil {
		elapsed := int(max(0, time.Since(d.StartedAt)).Seconds())
		message += fmt.Sprintf("\nБумаги (%d) — %s\nСтарт — %s\nС начала прошло %d мин %d с",
			len(d.Symbols), strings.Join(d.Symbols, ", "), timestamp(&d.StartedAt), elapsed/60, elapsed%60)
	}
	return message
}

func (c *PortfolioCommands) sendRefreshStatus(ctx context.Context, messageID int64, jobID, message string) error {
	return c.showScreen(ctx, messageID, message, [][]telegramButton{{{Text: "Проверить статус", CallbackData: "research:job:" + jobID}}})
}
