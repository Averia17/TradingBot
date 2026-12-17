package notifications

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

type healthTarget struct {
	Name                string `json:"name"`
	URL                 string `json:"url"`
	Mode                string `json:"mode"`
	TokenEnv            string `json:"token_env"`
	Alert               bool   `json:"alert"`
	StartupGraceSeconds *int   `json:"startup_grace_seconds"`
}

type healthChecks struct {
	targets         []healthTarget
	brokers, topics []string
	client          *http.Client
}

var healthCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)
var healthEnv = regexp.MustCompile(`^[A-Z][A-Z0-9_]{1,79}$`)

func (c *PortfolioCommands) ConfigureHealth(config string, brokers, topics []string) error {
	var targets []healthTarget
	decoder := json.NewDecoder(strings.NewReader(config))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&targets); err != nil || len(targets) > 24 || targets == nil || !json.Valid([]byte(config)) {
		return errors.New("invalid TRADINGBOT_TELEGRAM_HEALTH_TARGETS")
	}
	names := make(map[string]bool)
	for _, target := range targets {
		u, err := url.Parse(target.URL)
		if target.Name == "" || len([]rune(target.Name)) > 60 || names[target.Name] ||
			strings.IndexFunc(target.Name, unicode.IsControl) >= 0 || err != nil || u.Hostname() == "" ||
			(u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Fragment != "" ||
			(target.TokenEnv != "" && !healthEnv.MatchString(target.TokenEnv)) ||
			(target.StartupGraceSeconds != nil && (*target.StartupGraceSeconds < 0 || *target.StartupGraceSeconds > 600)) {
			return errors.New("invalid configured health target")
		}
		switch target.Mode {
		case "", "checks", "storage":
		default:
			return errors.New("invalid health target mode")
		}
		names[target.Name] = true
	}
	c.health = &healthChecks{targets: targets, brokers: brokers, topics: topics, client: &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	return nil
}

type healthResult struct{ name, code string }

const summaryFailureLimit = 5
const healthAlertInterval = 30 * time.Second
const healthStartupGrace = 90 * time.Second

func (c *PortfolioCommands) monitorHealth(ctx context.Context, target healthTarget) {
	grace := healthStartupGrace
	if target.StartupGraceSeconds != nil {
		grace = time.Duration(*target.StartupGraceSeconds) * time.Second
	}
	graceEnds := time.Now().Add(grace)
	var reportedFailure bool
	for ctx.Err() == nil {
		var failures []string
		for _, result := range c.health.probe(ctx, target) {
			if result.code != "ok" {
				failures = append(failures, result.name+" ("+result.code+")")
			}
		}
		failed := len(failures) != 0
		if !failed {
			graceEnds = time.Time{}
		}
		starting := time.Now().Before(graceEnds)
		if !starting && failed != reportedFailure && ctx.Err() == nil {
			message := "✅ Восстановлена готовность · " + target.Name
			if failed {
				message = "⚠️ Сервис недоступен · " + target.Name + "\n" + strings.Join(failures, "\n")
			}
			if err := c.telegram.Send(ctx, message); err != nil {
				slog.Warn("health alert delivery not confirmed", "target", target.Name, "error", err)
			} else {
				reportedFailure = failed
				slog.Info("health alert delivered", "target", target.Name, "unavailable", failed)
			}
		}
		delay := healthAlertInterval
		if starting {
			delay = min(5*time.Second, time.Until(graceEnds))
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type cachedHealthReport struct {
	key   string
	pages []string
}

func (c *PortfolioCommands) sendHealth(ctx context.Context, messageID int64, detailed bool) error {
	h := c.health
	if h == nil {
		return c.showScreen(ctx, messageID, "Проверки состояния системы пока не настроены.", nil)
	}
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	results := make([][]healthResult, len(h.targets)+1)
	var workers sync.WaitGroup
	workers.Go(func() { results[0] = h.kafka(checkCtx) })
	// Each check has a deadline. The bounded configuration caps simultaneous requests.
	for i, target := range h.targets {
		workers.Go(func() { results[i+1] = h.probe(checkCtx, target) })
	}
	workers.Wait()
	passed := []string{"OK · Notifications / Telegram"}
	var failed []string
	for _, group := range results {
		for _, result := range group {
			if result.code == "ok" {
				passed = append(passed, "OK · "+result.name)
			} else {
				failed = append(failed, "🔴 "+result.name+" ("+result.code+")")
			}
		}
	}
	if len(h.targets) == 0 {
		failed = append(failed, "🔴 Список сервисов и внешних API пуст")
	}
	header := fmt.Sprintf("✅ Состояние системы\nПроверок пройдено — %d", len(passed))
	if len(failed) != 0 {
		header = fmt.Sprintf("⚠️ Состояние системы\nСбоев — %d · проверок пройдено — %d", len(failed), len(passed))
	}
	rows := [][]telegramButton{{
		{Text: "Проверить снова", CallbackData: menuCallbackPrefix + "health"},
		{Text: "Все проверки", CallbackData: menuCallbackPrefix + "health_details"},
	}}
	lines := failed
	if detailed {
		lines = append(lines, passed...)
	} else if len(lines) > summaryFailureLimit {
		hidden := len(lines) - summaryFailureLimit
		lines = append(lines[:summaryFailureLimit:summaryFailureLimit], fmt.Sprintf("Ещё сбоев — %d", hidden))
	}
	var pages []string
	page := header
	for _, line := range lines {
		// 1500 code points comfortably fit even with UTF-16 surrogate pairs.
		if len([]rune(page))+len([]rune(line))+1 > 1500 {
			pages = append(pages, page)
			page = header
		}
		page += "\n" + line
	}
	if !detailed {
		return c.showScreen(ctx, messageID, page, rows)
	}
	pages = append(pages, page)
	sum := sha256.Sum256([]byte(strings.Join(pages, "\n")))
	c.healthReport = cachedHealthReport{base64.RawURLEncoding.EncodeToString(sum[:12]), pages}
	return c.showHealthPage(ctx, messageID, 0)
}

func (c *PortfolioCommands) handleHealthPage(ctx context.Context, id, data string, messageID int64) error {
	key, pageText, found := strings.Cut(data, ":")
	page, err := strconv.Atoi(pageText)
	if !found || len(c.healthReport.pages) == 0 || err != nil || page < 0 ||
		page >= len(c.healthReport.pages) || key != c.healthReport.key {
		c.acknowledgeCallback(ctx, id, "")
		return c.showScreen(ctx, messageID, "Этот список проверок устарел.",
			[][]telegramButton{{menuButton("Проверить заново", "health_details")}})
	}
	c.acknowledgeCallback(ctx, id, "")
	return c.showHealthPage(ctx, messageID, page)
}

func (c *PortfolioCommands) showHealthPage(ctx context.Context, messageID int64, page int) error {
	report := c.healthReport
	text := report.pages[page]
	var rows [][]telegramButton
	if len(report.pages) > 1 {
		pageButton := func(label string, target int) telegramButton {
			return telegramButton{Text: label, CallbackData: fmt.Sprintf("health-page:%s:%d", report.key, target)}
		}
		var nav []telegramButton
		if page > 0 {
			nav = append(nav, pageButton("← Предыдущая", page-1))
		}
		if page+1 < len(report.pages) {
			nav = append(nav, pageButton("Следующая →", page+1))
		}
		rows = append(rows, nav)
		text += fmt.Sprintf("\n\nСтраница %d из %d", page+1, len(report.pages))
	}
	rows = append(rows, []telegramButton{menuButton("К сводке", "health"), menuButton("Повторить все проверки", "health_details")})
	return c.showScreen(ctx, messageID, text, rows)
}

func (h *healthChecks) probe(ctx context.Context, target healthTarget) []healthResult {
	single := func(code string) []healthResult { return []healthResult{{target.Name, code}} }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL, nil)
	if err != nil {
		return single("invalid_request")
	}
	if target.TokenEnv != "" {
		token := os.Getenv(target.TokenEnv)
		if token == "" {
			return single("missing_credentials")
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		var network net.Error
		if errors.As(err, &network) && network.Timeout() {
			return single("timeout")
		}
		var dns *net.DNSError
		if errors.As(err, &dns) {
			return single("dns_failure")
		}
		return single("connection_failed")
	}
	defer resp.Body.Close()
	ok := resp.StatusCode >= 200 && resp.StatusCode < 300
	status := fmt.Sprintf("HTTP %d", resp.StatusCode)
	if target.Mode == "" {
		if ok {
			return single("ok")
		}
		return single(status)
	}
	body, err := readBoundedBody(resp.Body, 8<<10)
	if err != nil {
		return single("invalid_readiness_response")
	}
	if target.Mode == "storage" {
		var ready struct {
			Status         string `json:"status"`
			StorageEnabled bool   `json:"storage_enabled"`
			Error          string `json:"error"`
		}
		if json.Unmarshal(body, &ready) == nil {
			if ok && ready.Status == "ok" && ready.StorageEnabled {
				return single("ok")
			}
			if ok && ready.Status == "ok" {
				return single("storage_disabled")
			}
			if ready.Error == "storage_unavailable" || ready.Error == "paper_storage_unavailable" {
				return single(ready.Error)
			}
		}
		if ok {
			return single("invalid_readiness_response")
		}
		return single(status)
	}
	var report struct {
		Checks map[string]string `json:"checks"`
	}
	if json.Unmarshal(body, &report) != nil || len(report.Checks) == 0 || len(report.Checks) > 16 {
		if !ok {
			return single(status)
		}
		return single("invalid_readiness_response")
	}
	results := make([]healthResult, 0, len(report.Checks)+1)
	hasFailure := false
	for _, name := range slices.Sorted(maps.Keys(report.Checks)) {
		code := report.Checks[name]
		if !healthCode.MatchString(name) || !healthCode.MatchString(code) {
			return single("invalid_readiness_response")
		}
		hasFailure = hasFailure || code != "ok"
		results = append(results, healthResult{target.Name + " / " + name, code})
	}
	if !ok && !hasFailure {
		results = append(results, healthResult{target.Name, status})
	}
	return results
}

func (h *healthChecks) kafka(ctx context.Context) []healthResult {
	if len(h.brokers) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	client, err := kgo.NewClient(kgo.SeedBrokers(h.brokers...))
	if err != nil {
		return []healthResult{{"Kafka", "invalid_configuration"}}
	}
	defer client.Close()
	req := kmsg.NewPtrMetadataRequest()
	for _, topic := range h.topics {
		req.Topics = append(req.Topics, kmsg.MetadataRequestTopic{Topic: &topic})
	}
	resp, err := req.RequestWith(ctx, client)
	if err != nil || len(resp.Brokers) == 0 {
		return []healthResult{{"Kafka", "metadata_unavailable"}}
	}
	results := []healthResult{{"Kafka", "ok"}}
	for _, topic := range h.topics {
		code := "topic_unavailable"
		for _, metadata := range resp.Topics {
			if metadata.Topic != nil && *metadata.Topic == topic && metadata.ErrorCode == 0 && len(metadata.Partitions) > 0 {
				code = "ok"
				for _, partition := range metadata.Partitions {
					if partition.ErrorCode != 0 || partition.Leader < 0 {
						code = "partition_unavailable"
						break
					}
				}
			}
		}
		results = append(results, healthResult{"Kafka / " + topic, code})
	}
	return results
}
