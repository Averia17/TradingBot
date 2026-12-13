package notifications

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	researchOpenCallback = "research:open"
	researchBriefTitle   = "Краткий анализ"
	maxResearchResponse  = 8 << 20
	maxResearchSections  = 123
	maxResearchTitle     = 100
	researchPageSize     = 3500 // UTF-16 units with room for the Telegram page heading.
)

var lowerHexDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

type researchClient struct {
	client       *http.Client
	endpoint     url.URL
	refreshToken string
	receipts     *DeliveryReceipts
}

type researchReport struct {
	SchemaVersion string            `json:"schema_version"`
	Status        string            `json:"status"`
	ID            string            `json:"report_id"`
	AsOf          *time.Time        `json:"as_of"`
	Sections      []researchSection `json:"sections"`
}

type researchSection struct {
	Title string `json:"title"`
	Text  string `json:"text"`
}

type cachedResearch struct {
	key   string
	jobID string
	asOf  *time.Time
	pages []researchSection
}

// ConfigureResearch enables archived TradingAgents reports before Run starts.
func (c *PortfolioCommands) ConfigureResearch(rawURL string) error {
	endpoint, err := url.Parse(rawURL)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.Opaque != "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" ||
		(endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawPath != "" {
		return errors.New("TRADINGBOT_TELEGRAM_RESEARCH_URL must contain an HTTP or HTTPS origin")
	}
	endpoint.Path = "/v1/research/portfolio-report"
	c.research = &researchClient{
		endpoint: *endpoint,
		client: &http.Client{
			Timeout: 8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	return nil
}

func (c *researchClient) fetch(ctx context.Context) (researchReport, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.endpoint.String(), nil)
	if err != nil {
		return researchReport{}, "", errors.New("cannot build TradingAgents report request")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return researchReport{}, "", errors.New("TradingAgents report transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return researchReport{}, "", fmt.Errorf("TradingAgents report returned HTTP %d", resp.StatusCode)
	}
	body, err := readBoundedBody(resp.Body, maxResearchResponse)
	if err != nil {
		return researchReport{}, "", errors.New("TradingAgents report could not be read")
	}
	var report researchReport
	if !decodeResearchJSON(body, &report) || !report.valid() {
		return researchReport{}, "", errors.New("TradingAgents report response was invalid")
	}
	if report.Status == "not_available" {
		var fields map[string]json.RawMessage
		if json.Unmarshal(body, &fields) != nil || len(fields) != 2 {
			return researchReport{}, "", errors.New("TradingAgents unavailable response contains report fields")
		}
	}
	sum := sha256.Sum256(body)
	return report, base64.RawURLEncoding.EncodeToString(sum[:12]), nil
}

func decodeResearchJSON(body []byte, target any) bool {
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	return decoder.Decode(target) == nil && decoder.Decode(new(any)) == io.EOF
}

func (r researchReport) valid() bool {
	if r.SchemaVersion != "1.0" {
		return false
	}
	switch r.Status {
	case "not_available":
		return r.ID == "" && r.AsOf == nil && len(r.Sections) == 0
	case "ready":
		if !lowerHexDigest.MatchString(r.ID) || r.AsOf == nil || r.AsOf.IsZero() ||
			len(r.Sections) == 0 || len(r.Sections) > maxResearchSections {
			return false
		}
		for _, section := range r.Sections {
			if strings.TrimSpace(section.Title) == "" || utf8.RuneCountInString(section.Title) > maxResearchTitle ||
				strings.TrimSpace(section.Text) == "" {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func researchOpenButton() telegramButton {
	return telegramButton{Text: "Последний отчёт", CallbackData: researchOpenCallback}
}

func (c *PortfolioCommands) sendResearch(ctx context.Context, messageID int64) error {
	report, key, err := c.research.fetch(ctx)
	if err != nil {
		slog.Warn("TradingAgents report unavailable", "error", err)
		return c.showScreen(ctx, messageID, "Отчёт TradingAgents сейчас недоступен.",
			[][]telegramButton{{{Text: "Попробовать снова", CallbackData: researchOpenCallback}}})
	}
	if report.Status == "not_available" {
		var rows [][]telegramButton
		if c.refreshEnabled() {
			rows = append(rows, []telegramButton{researchRefreshButton()})
		}
		return c.showScreen(ctx, messageID, "Сохранённых отчётов TradingAgents пока нет.", rows)
	}
	return c.sendResearchPage(ctx, messageID, 0, c.cacheResearch(report, key, ""))
}

func (c *PortfolioCommands) handleResearchCallback(ctx context.Context, id, data string, messageID int64) error {
	if data == researchOpenCallback {
		c.acknowledgeCallback(ctx, id, "Загружаю отчёт…")
		return c.sendResearch(ctx, messageID)
	}
	if data == researchRefreshCallback && c.refreshEnabled() {
		c.acknowledgeCallback(ctx, id, "Запрашиваю запуск…")
		return c.startResearch(ctx, messageID, "callback:"+id)
	}
	if jobID, ok := strings.CutPrefix(data, "research:job:"); ok {
		if !c.refreshEnabled() || !researchUUID.MatchString(jobID) {
			return c.answerCallback(ctx, id, "Статус этого задания недоступен.")
		}
		c.acknowledgeCallback(ctx, id, "Проверяю статус…")
		return c.sendResearchJobStatus(ctx, messageID, jobID)
	}
	parts := strings.Split(data, ":")
	if len(parts) != 3 {
		return c.answerCallback(ctx, id, "Кнопка устарела. Откройте /start.")
	}
	page, err := strconv.Atoi(parts[2])
	if err != nil || page < 0 {
		return c.answerCallback(ctx, id, "Страница недоступна.")
	}
	report := c.findResearch(parts[1])
	if page >= len(report.pages) {
		c.acknowledgeCallback(ctx, id, "")
		return c.showScreen(ctx, messageID, "Эта страница отчёта устарела.", [][]telegramButton{{researchOpenButton()}})
	}
	c.acknowledgeCallback(ctx, id, "")
	return c.sendResearchPage(ctx, messageID, page, report)
}

func (c *PortfolioCommands) cacheResearch(report researchReport, key, jobID string) cachedResearch {
	index := 0
	if jobID != "" {
		index = 1
	}
	c.researchMu.Lock()
	defer c.researchMu.Unlock()
	if c.researchReports[index].key != key {
		c.researchReports[index] = cachedResearch{key: key, jobID: jobID, asOf: report.AsOf, pages: researchPages(report.Sections)}
	}
	return c.researchReports[index]
}

func (c *PortfolioCommands) findResearch(key string) cachedResearch {
	c.researchMu.Lock()
	defer c.researchMu.Unlock()
	for _, report := range c.researchReports {
		if report.key == key {
			return report
		}
	}
	return cachedResearch{}
}

func (c *PortfolioCommands) sendResearchPage(ctx context.Context, messageID int64, page int, report cachedResearch) error {
	navigation := func(label string, index int) telegramButton {
		return telegramButton{Text: label, CallbackData: fmt.Sprintf("research:%s:%d", report.key, index)}
	}
	var nav []telegramButton
	if page > 0 {
		label := "← Предыдущая"
		if report.pages[page-1].Title == researchBriefTitle && report.pages[page].Title != researchBriefTitle {
			label = "К краткому анализу"
		}
		nav = append(nav, navigation(label, page-1))
	}
	if page+1 < len(report.pages) {
		label := "Следующая →"
		if report.pages[page].Title == researchBriefTitle && report.pages[page+1].Title != researchBriefTitle {
			label = "Полный отчёт"
		}
		nav = append(nav, navigation(label, page+1))
	}
	var rows [][]telegramButton
	if len(nav) != 0 {
		rows = append(rows, nav)
	}
	heading := "Сохранённый отчёт TradingAgents"
	if report.jobID == "" {
		rows = append(rows, []telegramButton{{Text: "Обновить отчёт", CallbackData: researchOpenCallback}})
	} else {
		heading = "Анализ TradingAgents завершён"
	}
	content := report.pages[page]
	text := fmt.Sprintf("%s\nПоследний портфельный снимок: %s\nСтраница %d из %d\n\n%s\n\n%s",
		heading, timestamp(report.asOf), page+1, len(report.pages), content.Title, content.Text)
	return c.showScreen(ctx, messageID, text, rows)
}

func researchPages(sections []researchSection) []researchSection {
	pages := make([]researchSection, 0, len(sections))
	for _, section := range sections {
		title := cleanResearchText(section.Title)
		text := cleanResearchText(section.Text)
		start := len(pages)
		for len(text) > 0 {
			cut := len(text)
			units, lineBreak := 0, 0
			for index, r := range text {
				units += utf16.RuneLen(r)
				if units > researchPageSize {
					cut = index
					if lineBreak > 0 {
						cut = lineBreak
					}
					break
				}
				if r == '\n' && units >= researchPageSize/2 {
					lineBreak = index + 1
				}
			}
			if content := strings.TrimSpace(text[:cut]); content != "" {
				pages = append(pages, researchSection{Title: title, Text: content})
			}
			text = text[cut:]
		}
		if len(pages) == start {
			pages = append(pages, researchSection{Title: title, Text: "Текст раздела недоступен."})
		}
	}
	return pages
}

func cleanResearchText(text string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			return ' '
		}
		return r
	}, text)
}
