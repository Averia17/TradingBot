package notifications

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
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
func (c *PortfolioCommands) ConfigureResearchRefresh(token string) error {
	if c.research == nil || !lowerHexDigest.MatchString(token) {
		return errors.New("Telegram research refresh requires a research origin and a 64-character lowercase hexadecimal token")
	}
	c.research.refreshToken = token
	return nil
}

func (c *PortfolioCommands) refreshEnabled() bool {
	return c.research != nil && c.research.refreshToken != ""
}

func researchRefreshButton() telegramButton {
	return telegramButton{Text: "Запустить анализ TradingAgents", CallbackData: researchRefreshCallback}
}

func (c *PortfolioCommands) portfolioResearchButton() telegramButton {
	if c.refreshEnabled() {
		return researchRefreshButton()
	}
	return researchOpenButton()
}

func (c *PortfolioCommands) researchRequestID(event string) string {
	// UUID derived from the exact Telegram message or callback makes redelivery
	// safe even after this process has restarted.
	sum := sha256.Sum256([]byte(fmt.Sprintf("telegram-research:%s:%d:%d:%s", c.telegram.botID, c.ownerID, c.telegram.chatID, event)))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}

func (c *PortfolioCommands) startResearch(ctx context.Context, event string) error {
	job, err := c.research.requestRefresh(ctx, http.MethodPost, "", c.researchRequestID(event))
	switch {
	case errors.Is(err, errResearchNoTargets):
		return c.telegram.Send(ctx, "Список наблюдения пуст, открытых позиций PAPER нет. Выберите бумагу через /papers available и добавьте её через /papers add.")
	case errors.Is(err, errResearchAccountUnavailable):
		return c.telegram.Send(ctx, "TradingAgents не получил актуальное состояние счёта PAPER. Проверьте Accounts через /health.")
	case errors.Is(err, errResearchMarketUnavailable):
		return c.telegram.Send(ctx, "Для выбранных бумаг нет актуальных данных в архиве. Проверьте публикацию рыночных данных, затем запустите /research.")
	case errors.Is(err, errResearchAdmissionStale):
		return c.telegram.Send(ctx, "Снимок счёта устарел, пока создавалось задание. Запустите /research ещё раз, чтобы взять свежий снимок.")
	case errors.Is(err, errResearchInputUnavailable):
		return c.telegram.Send(ctx, "Актуальные данные для запуска TradingAgents пока недоступны. Проверьте счёт PAPER и обновление архива рыночных данных.")
	case errors.Is(err, errWatchlistRefreshPending):
		return c.telegram.Send(ctx, "TradingAgents ещё анализирует предыдущий список бумаг. После завершения запустите /research снова.")
	}
	if err != nil {
		slog.Warn("TradingAgents refresh was not confirmed", "error", err)
		return c.telegram.Send(ctx, "Подтверждение запуска анализа TradingAgents сейчас недоступно. Проверьте Trading API через /health. Задание могло попасть в очередь.")
	}
	if job.Status == "completed" {
		return c.sendResearchJobStatus(ctx, job.ID)
	}
	return c.sendRefreshJob(ctx, job)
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

func (c *PortfolioCommands) sendResearchJobStatus(ctx context.Context, jobID string) error {
	job, err := c.research.requestRefresh(ctx, http.MethodGet, jobID, "")
	if errors.Is(err, errResearchJobNotFound) {
		return c.telegram.Send(ctx, "Это задание TradingAgents больше недоступно.")
	}
	if err != nil {
		slog.Warn("TradingAgents refresh status unavailable", "error", err)
		return c.sendRefreshStatus(ctx, jobID, "Статус этого анализа TradingAgents сейчас недоступен.")
	}
	return c.sendRefreshJob(ctx, job)
}

func (c *PortfolioCommands) sendRefreshJob(ctx context.Context, job researchRefreshJob) error {
	switch job.Status {
	case "queued":
		return c.sendRefreshStatus(ctx, job.ID, "Анализ TradingAgents в очереди.")
	case "leased":
		return c.sendRefreshStatus(ctx, job.ID, job.progressMessage())
	case "failed":
		message := "Анализ TradingAgents завершился ошибкой. Причина в записи задания отсутствует."
		if job.StopReason == "research_attempts_exhausted" {
			message = "Анализ TradingAgents завершился ошибкой. Все попытки исчерпаны без подтверждённого результата."
		}
		return c.telegram.Send(ctx, message+"\nНайдите последнее уведомление worker или журнал по этому заданию.\n\nЗадание — "+job.ID)
	case "expired":
		message := "Истёк срок выполнения анализа TradingAgents."
		if job.StopReason == "research_snapshot_expired" {
			message = "Истёк срок актуальности снимка портфеля для анализа TradingAgents."
		}
		return c.telegram.Send(ctx, message+"\nЗапустите /research на свежих данных.\n\nЗадание — "+job.ID)
	case "completed":
		sum := sha256.Sum256([]byte(job.ID + ":" + job.Report.ID))
		key := base64.RawURLEncoding.EncodeToString(sum[:12])
		return c.sendResearchPage(ctx, 0, c.cacheResearch(*job.Report, key, job.ID))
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

func (c *PortfolioCommands) sendRefreshStatus(ctx context.Context, jobID, message string) error {
	keyboard := &telegramKeyboard{Rows: [][]telegramButton{{{Text: "Проверить статус", CallbackData: "research:job:" + jobID}}}}
	return c.telegram.sendMessage(ctx, message, keyboard)
}
