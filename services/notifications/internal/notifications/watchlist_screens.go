package notifications

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

const (
	watchlistSearchPrompt = "Введите начало тикера, например NV."
	watchlistPageSize     = 8
)

type watchlistView struct {
	action string
	prefix string
	page   int
}

func (v watchlistView) callback() string {
	return fmt.Sprintf("papers:list:%s:%s:%d", v.action, v.prefix, v.page)
}

func (v watchlistView) selection(step, symbol string) string {
	return fmt.Sprintf("papers:%s:%s:%s:%d:%s", step, v.action, v.prefix, v.page, symbol)
}

func (c *PortfolioCommands) handleWatchlistCallback(ctx context.Context, id, data string, messageID int64) error {
	switch data {
	case watchlistOpenCallback:
		c.acknowledgeCallback(ctx, id, "Загружаю список…")
		return c.sendWatchlist(ctx, messageID, watchlistView{}, nil)
	case watchlistAvailableCallback:
		c.acknowledgeCallback(ctx, id, "Загружаю доступные бумаги…")
		return c.sendWatchlist(ctx, messageID, watchlistView{action: "add"}, nil)
	case "papers:search":
		c.acknowledgeCallback(ctx, id, "")
		return c.telegram.sendMessageWithPreview(ctx, watchlistSearchPrompt, struct {
			ForceReply  bool   `json:"force_reply"`
			Placeholder string `json:"input_field_placeholder"`
		}{true, "Например, NV"}, true)
	}
	parts := strings.Split(data, ":")
	if len(parts) != 5 && len(parts) != 6 {
		return c.answerCallback(ctx, id, "Кнопка устарела. Откройте список наблюдения.")
	}
	view := watchlistView{action: parts[2], prefix: parts[3]}
	page, err := strconv.Atoi(parts[4])
	if err != nil || page < 0 || page >= (30+watchlistPageSize-1)/watchlistPageSize ||
		(view.action != "add" && (view.action != "remove" || view.prefix != "")) ||
		(view.prefix != "" && !watchlistTicker.MatchString(view.prefix)) {
		return c.answerCallback(ctx, id, "Список недоступен. Откройте его заново.")
	}
	view.page = page
	if parts[1] == "list" && len(parts) == 5 {
		c.acknowledgeCallback(ctx, id, "Загружаю список…")
		return c.sendWatchlist(ctx, messageID, view, nil)
	}
	if len(parts) != 6 || !watchlistTicker.MatchString(parts[5]) {
		return c.answerCallback(ctx, id, "Тикер недоступен. Откройте список заново.")
	}
	symbol := parts[5]
	switch parts[1] {
	case "pick":
		c.acknowledgeCallback(ctx, id, "")
		label, question, style := "Добавить "+symbol, "Добавить "+symbol+" в список наблюдения?", "primary"
		if view.action == "remove" {
			label, question, style = "Убрать "+symbol, "Убрать "+symbol+" из списка наблюдения?", "danger"
		}
		return c.showScreen(ctx, messageID, question,
			[][]telegramButton{
				{{Text: label, CallbackData: view.selection("apply", symbol), Style: style}},
				{{Text: "Отмена", CallbackData: view.callback()}},
			})
	case "apply":
		c.acknowledgeCallback(ctx, id, "Сохраняю список…")
		request := watchlistRequest{SchemaVersion: "1.0", ID: c.researchRequestID("watchlist:callback:" + id),
			Action: view.action, Symbol: symbol}
		return c.sendWatchlist(ctx, messageID, watchlistView{}, &request)
	default:
		return c.answerCallback(ctx, id, "Кнопка устарела. Откройте список наблюдения.")
	}
}

func (c *PortfolioCommands) searchWatchlist(ctx context.Context, text string) error {
	prefix := strings.ToUpper(strings.TrimSpace(text))
	if !watchlistTicker.MatchString(prefix) {
		return c.showScreen(ctx, 0, "Введите тикер латиницей. Например, NVDA.",
			[][]telegramButton{{{Text: "Найти по тикеру", CallbackData: "papers:search"}}})
	}
	return c.sendWatchlist(ctx, 0, watchlistView{action: "add", prefix: prefix}, nil)
}

func (c *PortfolioCommands) showWatchlistPicker(ctx context.Context, messageID int64, view watchlistView, symbols []string, more bool) error {
	title, hint := "Добавить бумагу", "Выберите тикер."
	if view.action == "remove" {
		title = "Убрать из списка"
	}
	if view.prefix != "" {
		title += " · " + view.prefix
	}
	if len(symbols) == 0 {
		hint = "Подходящих бумаг нет."
	} else if more {
		hint = "Показаны первые 30. Уточните тикер через поиск."
	}
	pages := max(1, (len(symbols)+watchlistPageSize-1)/watchlistPageSize)
	view.page = min(view.page, pages-1)
	start := view.page * watchlistPageSize
	slice := symbols[start:min(start+watchlistPageSize, len(symbols))]
	var rows [][]telegramButton
	for len(slice) > 0 {
		n := min(2, len(slice))
		row := make([]telegramButton, 0, n)
		for _, symbol := range slice[:n] {
			row = append(row, telegramButton{Text: symbol, CallbackData: view.selection("pick", symbol)})
		}
		rows = append(rows, row)
		slice = slice[n:]
	}
	var navigation []telegramButton
	if view.page > 0 {
		previous := view
		previous.page--
		navigation = append(navigation, telegramButton{Text: "← Предыдущая", CallbackData: previous.callback()})
	}
	if view.page+1 < pages {
		next := view
		next.page++
		navigation = append(navigation, telegramButton{Text: "Следующая →", CallbackData: next.callback()})
	}
	if len(navigation) > 0 {
		rows = append(rows, navigation)
		hint += fmt.Sprintf("\nСтраница %d из %d", view.page+1, pages)
	}
	if view.action == "add" {
		rows = append(rows, []telegramButton{{Text: "Найти по тикеру", CallbackData: "papers:search"}})
	}
	rows = append(rows, []telegramButton{{Text: "К списку наблюдения", CallbackData: watchlistOpenCallback}})
	return c.showScreen(ctx, messageID, title+"\n"+hint, rows)
}
