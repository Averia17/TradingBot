package notifications

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

const (
	researchPapersPerPage = 12
	researchPickerLabel   = "Детали по бумаге"
)

var errResearchReportStale = errors.New("saved report is no longer available")

func researchReportButton(label, key, view, page string) telegramButton {
	return telegramButton{Text: label, CallbackData: "research:" + key + ":" + view + ":" + page}
}

func researchPickerButton(key string) telegramButton {
	button := researchReportButton(researchPickerLabel, key, "list", "0")
	button.Style = "primary"
	return button
}

func jupiterResearchJobID(key string) (string, bool) {
	jobID, found := strings.CutPrefix(key, jupiterResearchKeyPrefix)
	return jobID, found && researchUUID.MatchString(jobID)
}

func (c *PortfolioCommands) handleResearchNavigation(ctx context.Context, id, data string, messageID int64) error {
	parts := strings.Split(data, ":")
	if len(parts) != 3 && len(parts) != 4 {
		return c.answerCallback(ctx, id, "Кнопка устарела. Откройте /start.")
	}
	key, view := parts[1], ""
	_, jupiter := jupiterResearchJobID(key)
	if !jupiter && !researchKey.MatchString(key) && !researchUUID.MatchString(key) {
		return c.answerCallback(ctx, id, "Кнопка устарела. Откройте /start.")
	}
	if len(parts) == 4 {
		view = parts[2]
	}
	changes := jupiter && view == "changes" && parts[len(parts)-1] == "open"
	paper := -1
	if view != "" && view != "list" && !changes {
		index, err := strconv.Atoi(view)
		if err != nil || index < 0 || index >= maxResearchSections {
			return c.answerCallback(ctx, id, "Бумага недоступна.")
		}
		paper = index
	}
	var page int
	pageValue := parts[len(parts)-1]
	chart := paper >= 0 && pageValue == "chart"
	if pageValue == "open" && (paper >= 0 || (jupiter && view == "list") || changes) {
		messageID = 0
	} else if !chart {
		var err error
		page, err = strconv.Atoi(pageValue)
		if err != nil || page < 0 {
			return c.answerCallback(ctx, id, "Страница недоступна.")
		}
	}
	c.acknowledgeCallback(ctx, id, "")
	report, err := c.loadResearch(ctx, key)
	if err != nil {
		if chart {
			messageID = 0
		}
		message := "Отчёт TradingAgents сейчас недоступен. Попробуйте ещё раз."
		if errors.Is(err, errResearchReportStale) {
			message = "Этот отчёт больше недоступен. Откройте последний сохранённый отчёт."
		} else {
			slog.Warn("TradingAgents report navigation unavailable", "error", err)
			messageID = 0 // Leave the original buttons available for retry.
		}
		if jupiter {
			if errors.Is(err, errResearchReportStale) {
				message = "Сохранённый отчёт Jupiter по этому заданию недоступен."
			}
			return c.showScreen(ctx, 0, message, nil)
		}
		return c.showScreen(ctx, messageID, message, [][]telegramButton{{researchOpenButton()}})
	}
	switch {
	case changes:
		for i, section := range report.pages {
			if section.Title == researchChangesTitle {
				return c.sendResearchPage(ctx, messageID, i, report)
			}
		}
		return c.showScreen(ctx, messageID, "Сравнение с предыдущим отчётом недоступно.", nil)
	case chart && paper < len(report.symbols):
		symbol := report.symbols[paper]
		return c.sendResearchChart(ctx, messageID, symbol, report.charts[symbol])
	case view == "list" && len(report.symbols) != 0 && page <= (len(report.symbols)-1)/researchPapersPerPage:
		return c.sendResearchPicker(ctx, messageID, report, page)
	case paper >= 0 && paper < len(report.symbols) && page < len(report.paperPages[report.symbols[paper]]):
		return c.sendResearchPaper(ctx, messageID, report, paper, page)
	case view == "" && page < len(report.pages):
		return c.sendResearchPage(ctx, messageID, page, report)
	default:
		return c.showScreen(ctx, 0, "Эта страница отчёта недоступна.", [][]telegramButton{{researchOpenButton()}})
	}
}

func (c *PortfolioCommands) loadResearch(ctx context.Context, key string) (cachedResearch, error) {
	if cached := c.findResearch(key); cached.key != "" {
		return cached, nil
	}
	if jobID, ok := jupiterResearchJobID(key); ok {
		if c.jupiterResearch == nil {
			return cachedResearch{}, errResearchReportStale
		}
		report, _, err := c.jupiterResearch.fetchReport(ctx, jobID)
		if err != nil {
			return cachedResearch{}, err
		}
		if report.Status != "ready" {
			return cachedResearch{}, errResearchReportStale
		}
		return c.cacheResearch(report, key), nil
	}
	if researchUUID.MatchString(key) {
		if !c.refreshEnabled() {
			return cachedResearch{}, errResearchReportStale
		}
		job, err := c.research.requestRefresh(ctx, http.MethodGet, key, "")
		if errors.Is(err, errResearchJobNotFound) {
			return cachedResearch{}, errResearchReportStale
		}
		if err != nil {
			return cachedResearch{}, err
		}
		if job.Report == nil {
			return cachedResearch{}, errResearchReportStale
		}
		return c.cacheResearch(*job.Report, key), nil
	}
	report, currentKey, err := c.research.fetch(ctx)
	if err != nil {
		return cachedResearch{}, err
	}
	if currentKey != key || report.Status != "ready" {
		return cachedResearch{}, errResearchReportStale
	}
	return c.cacheResearch(report, key), nil
}

func (c *PortfolioCommands) sendResearchPicker(ctx context.Context, messageID int64, report cachedResearch, page int) error {
	start := page * researchPapersPerPage
	end := min(start+researchPapersPerPage, len(report.symbols))
	buttons := make([]telegramButton, 0, end-start)
	for i := start; i < end; i++ {
		buttons = append(buttons, researchReportButton(report.symbols[i], report.key, strconv.Itoa(i), "open"))
	}
	var rows [][]telegramButton
	for row := range slices.Chunk(buttons, 3) {
		rows = append(rows, row)
	}
	pages := (len(report.symbols)-1)/researchPapersPerPage + 1
	text := "Выберите бумагу из отчёта TradingAgents\nСнимок — " + timestamp(report.asOf)
	if pages > 1 {
		text += fmt.Sprintf("\nСтраница %d из %d", page+1, pages)
		rows = append(rows, researchPaperNavigation(report.key, "list", page, pages))
	}
	rows = append(rows, []telegramButton{{Text: "К краткому анализу", CallbackData: "research:" + report.key + ":0"}})
	return c.showScreen(ctx, messageID, text, rows)
}

func (c *PortfolioCommands) sendResearchPaper(ctx context.Context, messageID int64, report cachedResearch, paper, page int) error {
	sections := report.paperPages[report.symbols[paper]]
	view := strconv.Itoa(paper)
	content := sections[page]
	text := content.Title
	if len(sections) > 1 {
		text += fmt.Sprintf("\nСтраница %d из %d", page+1, len(sections))
	}
	text += "\n\n" + content.Text
	var rows [][]telegramButton
	if len(report.charts[report.symbols[paper]].points) != 0 {
		rows = append(rows, []telegramButton{researchReportButton("График", report.key, view, "chart")})
	}
	if nav := researchPaperNavigation(report.key, view, page, len(sections)); len(nav) != 0 {
		rows = append(rows, nav)
	}
	var tabs []telegramButton
	seen := make(map[string]bool)
	for index, section := range sections {
		_, label, _ := strings.Cut(section.Title, " • ")
		if seen[label] {
			continue
		}
		seen[label] = true
		if label == "Решение TradingAgents" {
			label = "Решение"
		}
		tabs = append(tabs, researchReportButton(label, report.key, view, strconv.Itoa(index)))
	}
	if len(tabs) > 1 {
		for row := range slices.Chunk(tabs, 2) {
			rows = append(rows, row)
		}
	}
	rows = append(rows, []telegramButton{researchPickerButton(report.key)})
	return c.showScreen(ctx, messageID, text, rows)
}

func researchPaperNavigation(key, view string, page, pages int) []telegramButton {
	var row []telegramButton
	if page > 0 {
		row = append(row, researchReportButton("← Предыдущая", key, view, strconv.Itoa(page-1)))
	}
	if page+1 < pages {
		row = append(row, researchReportButton("Следующая →", key, view, strconv.Itoa(page+1)))
	}
	return row
}
