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
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	researchOpenCallback     = "research:open"
	researchChartsHeader     = "X-TradingBot-Research-Charts"
	researchViewsHeader      = "X-TradingBot-Research-Views"
	researchSourcesHeader    = "X-TradingBot-Research-Sources"
	researchBriefTitle       = "Краткий анализ"
	researchChangesTitle     = "Что изменилось"
	researchSourcesTitle     = "Источники решения"
	jupiterResearchPath      = "/v1/research/jupiter-reports/"
	jupiterResearchKeyPrefix = "j"
	maxResearchResponse      = 8 << 20
	maxResearchSections      = 184 // Four portfolio sections and up to six sections for each of 30 papers.
	maxResearchTitle         = 100
	researchPageSize         = 3500 // UTF-16 units with room for the Telegram page heading.
)

var (
	lowerHexDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)
	researchKey    = regexp.MustCompile(`^[A-Za-z0-9_-]{16}$`)
)

type researchClient struct {
	client       *http.Client
	endpoint     url.URL
	refreshToken string
	reportToken  string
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
	Title      string              `json:"title"`
	Text       string              `json:"text"`
	PriceChart *researchPriceChart `json:"price_chart"`
}

type cachedResearch struct {
	key        string
	asOf       *time.Time
	pages      []researchSection
	symbols    []string
	paperPages map[string][]researchSection
	charts     map[string]paperPriceHistory
}

// ConfigureResearch enables archived TradingAgents reports before Run starts.
func (c *PortfolioCommands) ConfigureResearch(rawURL string) error {
	client, err := newResearchClient(rawURL, "/v1/research/portfolio-report")
	if err != nil {
		return err
	}
	c.research = client
	return nil
}

// ConfigureJupiterResearch enables read-only access to the completed Jupiter job named in a brief.
func (c *PortfolioCommands) ConfigureJupiterResearch(rawURL, token string) error {
	if !lowerHexDigest.MatchString(token) {
		return errors.New("Jupiter research reports require a 64-character lowercase hexadecimal token")
	}
	client, err := newResearchClient(rawURL, jupiterResearchPath)
	if err != nil {
		return err
	}
	client.reportToken = token
	c.jupiterResearch = client
	return nil
}

func newResearchClient(rawURL, path string) (*researchClient, error) {
	endpoint, err := url.Parse(rawURL)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" ||
		endpoint.User != nil || endpoint.Opaque != "" || endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" ||
		(endpoint.Path != "" && endpoint.Path != "/") || endpoint.RawPath != "" {
		return nil, errors.New("Telegram research URL must contain an HTTP or HTTPS origin")
	}
	endpoint.Path = path
	return &researchClient{
		endpoint: *endpoint,
		client: &http.Client{
			Timeout: 8 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

func (c *researchClient) fetch(ctx context.Context) (researchReport, string, error) {
	return c.fetchReport(ctx, "")
}

func (c *researchClient) fetchReport(ctx context.Context, jobID string) (researchReport, string, error) {
	endpoint := c.endpoint
	endpoint.Path += jobID
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return researchReport{}, "", errors.New("cannot build TradingAgents report request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(researchChartsHeader, "1")
	req.Header.Set(researchViewsHeader, "1")
	req.Header.Set(researchSourcesHeader, "1")
	if c.reportToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.reportToken)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return researchReport{}, "", errors.New("TradingAgents report transport failed")
	}
	defer resp.Body.Close()
	if jobID != "" && resp.StatusCode == http.StatusNotFound {
		return researchReport{}, "", errResearchReportStale
	}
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

func (c *PortfolioCommands) sendResearch(ctx context.Context, messageID int64, symbol string) error {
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
	cached := c.cacheResearch(report, key)
	if symbol == "" {
		return c.sendResearchPage(ctx, messageID, 0, cached)
	}
	index, found := slices.BinarySearch(cached.symbols, symbol)
	if !found {
		var rows [][]telegramButton
		if len(cached.symbols) != 0 {
			rows = append(rows, []telegramButton{researchPickerButton(cached.key)})
		}
		rows = append(rows, []telegramButton{researchOpenButton()})
		return c.showScreen(ctx, messageID, "В последнем отчёте TradingAgents нет деталей по "+symbol+".", rows)
	}
	return c.sendResearchPaper(ctx, messageID, cached, index, 0)
}

func (c *PortfolioCommands) handleResearchCallback(ctx context.Context, id, data string, messageID int64) error {
	if data == researchOpenCallback {
		c.acknowledgeCallback(ctx, id, "Загружаю отчёт…")
		return c.sendResearch(ctx, messageID, "")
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
	return c.handleResearchNavigation(ctx, id, data, messageID)
}

func (c *PortfolioCommands) cacheResearch(report researchReport, key string) cachedResearch {
	index := 0
	if _, ok := jupiterResearchJobID(key); ok {
		index = 2
	} else if researchUUID.MatchString(key) {
		index = 1
	}
	c.researchMu.Lock()
	defer c.researchMu.Unlock()
	if c.researchReports[index].key != key {
		entry := cachedResearch{key: key, asOf: report.AsOf, pages: researchPages(report.Sections),
			paperPages: make(map[string][]researchSection), charts: make(map[string]paperPriceHistory)}
		for _, page := range entry.pages {
			// Both portfolio report renderers use "TICKER • Section" for individual papers.
			symbol, _, found := strings.Cut(page.Title, " • ")
			if found && watchlistTicker.MatchString(symbol) {
				if len(entry.paperPages[symbol]) == 0 {
					entry.symbols = append(entry.symbols, symbol)
				}
				entry.paperPages[symbol] = append(entry.paperPages[symbol], page)
			}
		}
		for _, section := range report.Sections {
			symbol, label, _ := strings.Cut(section.Title, " • ")
			if label == "Рынок" && len(entry.paperPages[symbol]) != 0 {
				if _, seen := entry.charts[symbol]; !seen {
					entry.charts[symbol] = section.PriceChart.history()
				}
			}
		}
		slices.Sort(entry.symbols)
		c.researchReports[index] = entry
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
	content := report.pages[page]
	showingChanges := content.Title == researchChangesTitle
	var nav []telegramButton
	if page > 0 && (!showingChanges || report.pages[page-1].Title == researchChangesTitle) {
		label := "← Предыдущая"
		if report.pages[page-1].Title == researchBriefTitle && report.pages[page].Title != researchBriefTitle {
			label = "К краткому анализу"
		}
		nav = append(nav, navigation(label, page-1))
	}
	if page+1 < len(report.pages) && (report.pages[page+1].Title == researchChangesTitle) == showingChanges {
		label := "Следующая →"
		if report.pages[page].Title == researchBriefTitle && report.pages[page+1].Title != researchBriefTitle {
			label = "Полный отчёт"
		}
		nav = append(nav, navigation(label, page+1))
	}
	var rows [][]telegramButton
	if showingChanges {
		actions := []telegramButton{navigation("К краткому анализу", 0)}
		if len(report.symbols) != 0 {
			actions = append(actions, researchPickerButton(report.key))
		}
		rows = append(rows, actions)
	} else {
		var actions []telegramButton
		if len(report.symbols) != 0 {
			actions = append(actions, researchPickerButton(report.key))
		}
		if content.Title == researchBriefTitle {
			index := slices.IndexFunc(report.pages, func(section researchSection) bool { return section.Title == researchChangesTitle })
			if index >= 0 {
				actions = append(actions, navigation(researchChangesTitle, index))
			}
		}
		if len(actions) != 0 {
			rows = append(rows, actions)
		}
	}
	if len(nav) != 0 {
		rows = append(rows, nav)
	}
	heading := "Сохранённый отчёт TradingAgents"
	_, jupiter := jupiterResearchJobID(report.key)
	if jupiter {
		heading = "Сохранённый анализ TradingAgents · Jupiter"
	} else if researchUUID.MatchString(report.key) {
		heading = "Анализ TradingAgents завершён\nРекомендации PAPER. По этому отчёту заявки не создаются."
	} else {
		if c.jupiterPrimary {
			heading += " · PAPER"
		}
		rows = append(rows, []telegramButton{{Text: "Обновить отчёт", CallbackData: researchOpenCallback}})
	}
	if c.jupiterPrimary && !jupiter && content.Title == researchBriefTitle {
		content.Text = strings.NewReplacer("🟢 ", "", "🔴 ", "").Replace(content.Text)
	}
	text := fmt.Sprintf("%s\nПоследний портфельный снимок: %s\nСтраница %d из %d\n\n%s\n\n%s",
		heading, timestamp(report.asOf), page+1, len(report.pages), content.Title, content.Text)
	return c.showScreen(ctx, messageID, text, rows)
}

func researchPages(sections []researchSection) []researchSection {
	pages := make([]researchSection, 0, len(sections))
	for _, section := range sections {
		title := cleanResearchText(section.Title)
		text := cleanResearchText(section.Text)
		_, label, _ := strings.Cut(title, " • ")
		keepParagraphs := label == researchSourcesTitle || label == "Новости" || label == "Фундаментальные данные"
		start := len(pages)
		for len(text) > 0 {
			cut := len(text)
			units, lineBreak, blockBreak := 0, 0, 0
			for index, r := range text {
				units += utf16.RuneLen(r)
				if units > researchPageSize {
					cut = index
					if blockBreak > 0 {
						cut = blockBreak
					} else if lineBreak > 0 {
						cut = lineBreak
					}
					break
				}
				if r == '\n' && units >= researchPageSize/2 {
					lineBreak = index + 1
					if keepParagraphs && index > 0 && text[index-1] == '\n' {
						blockBreak = lineBreak
					}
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
