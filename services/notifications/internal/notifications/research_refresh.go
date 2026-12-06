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
	researchRefreshPoll     = 8 * time.Second
	researchRefreshWatch    = 15 * time.Minute
)

var (
	researchUUID                = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	errResearchInputUnavailable = errors.New("current TradingAgents inputs are unavailable")
	errWatchlistRefreshPending  = errors.New("TradingAgents job for a previous watchlist is active")
	errResearchJobNotFound      = errors.New("TradingAgents job not found")
	errInvalidResearchRefresh   = errors.New("TradingAgents refresh response was invalid")
)

type researchRefreshJob struct {
	SchemaVersion string          `json:"schema_version"`
	Status        string          `json:"status"`
	ID            string          `json:"job_id"`
	Report        *researchReport `json:"-"`
}

type researchWatch struct {
	jobID  string
	cancel context.CancelFunc
}

// ConfigureResearchRefresh enables owner-initiated research before Run starts.
func (c *PortfolioCommands) ConfigureResearchRefresh(token string) error {
	if c.research == nil || !lowerHexDigest.MatchString(token) {
		return errors.New("Telegram research refresh requires a research origin and a 64-character lowercase hexadecimal token")
	}
	c.research.refreshToken = token
	c.research.refreshPollEvery = researchRefreshPoll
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
	if errors.Is(err, errResearchInputUnavailable) {
		return c.telegram.Send(ctx, "Актуальные данные для запуска TradingAgents пока недоступны.")
	}
	if errors.Is(err, errWatchlistRefreshPending) {
		return c.telegram.Send(ctx, "TradingAgents ещё анализирует предыдущий список бумаг. После завершения запустите /research снова.")
	}
	if err != nil {
		slog.Warn("TradingAgents refresh was not confirmed", "error", err)
		return c.telegram.Send(ctx, "Подтверждение запуска анализа TradingAgents сейчас недоступно.")
	}
	if job.Status == "completed" {
		return c.sendResearchJobStatus(ctx, job.ID)
	}
	replyErr := c.sendRefreshJob(ctx, job)
	if job.pending() {
		c.watchResearchJob(ctx, job.ID)
	}
	return replyErr
}

func (c *researchClient) requestRefresh(ctx context.Context, method, jobID, requestID string) (researchRefreshJob, error) {
	endpoint := c.endpoint
	endpoint.Path = researchRefreshPath
	var body io.Reader
	if jobID != "" {
		endpoint.Path += "/" + jobID
	} else {
		body = strings.NewReader(fmt.Sprintf(`{"request_id":%q}`, requestID))
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return researchRefreshJob{}, errors.New("cannot build TradingAgents refresh request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.refreshToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return researchRefreshJob{}, errors.New("TradingAgents refresh transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && (method != http.MethodPost || resp.StatusCode != http.StatusAccepted) {
		var failure struct {
			Code string `json:"error"`
		}
		if resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusConflict {
			raw, err := readBoundedBody(resp.Body, 4<<10)
			if err == nil && json.Unmarshal(raw, &failure) == nil {
				if resp.StatusCode == http.StatusServiceUnavailable && failure.Code == "research_input_unavailable" {
					return researchRefreshJob{}, errResearchInputUnavailable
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
		return c.sendRefreshStatus(ctx, job.ID, "TradingAgents выполняет анализ.")
	case "failed":
		return c.telegram.Send(ctx, "Анализ TradingAgents завершился ошибкой.")
	case "expired":
		return c.telegram.Send(ctx, "Истёк срок выполнения анализа TradingAgents.")
	case "completed":
		sum := sha256.Sum256([]byte(job.ID + ":" + job.Report.ID))
		key := base64.RawURLEncoding.EncodeToString(sum[:12])
		return c.sendResearchPage(ctx, 0, c.cacheResearch(*job.Report, key, job.ID))
	default:
		return errors.New("unknown TradingAgents job status")
	}
}

func (c *PortfolioCommands) sendRefreshStatus(ctx context.Context, jobID, message string) error {
	keyboard := &telegramKeyboard{Rows: [][]telegramButton{{{Text: "Проверить статус", CallbackData: "research:job:" + jobID}}}}
	return c.telegram.sendMessage(ctx, message, keyboard)
}

func (c *PortfolioCommands) watchResearchJob(ctx context.Context, jobID string) {
	c.researchMu.Lock()
	if old := c.researchWatch; old != nil {
		if old.jobID == jobID {
			c.researchMu.Unlock()
			return
		}
		old.cancel()
	}
	ctx, cancel := context.WithTimeout(ctx, researchRefreshWatch)
	watch := &researchWatch{jobID: jobID, cancel: cancel}
	c.researchWatch = watch
	c.researchMu.Unlock()

	c.refreshWorkers.Go(func() {
		defer func() {
			cancel()
			c.researchMu.Lock()
			if c.researchWatch == watch {
				c.researchWatch = nil
			}
			c.researchMu.Unlock()
		}()
		poll := time.NewTicker(c.research.refreshPollEvery)
		defer poll.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-poll.C:
			}
			job, err := c.research.requestRefresh(ctx, http.MethodGet, jobID, "")
			if ctx.Err() != nil {
				return
			}
			if errors.Is(err, errResearchJobNotFound) {
				return
			}
			if err != nil || job.pending() {
				continue
			}
			if err := c.sendRefreshJob(ctx, job); err != nil && ctx.Err() == nil {
				slog.Warn("TradingAgents refresh result was not delivered", "job_id", jobID, "error", err)
			}
			return
		}
	})
}
