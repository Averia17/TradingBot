package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

const (
	watchlistPath              = "/v1/research/portfolio-watchlist"
	watchlistOpenCallback      = "papers:open"
	watchlistAvailableCallback = "papers:available"
	watchlistHelp              = "/papers — список наблюдения\n/papers available [префикс] — доступные бумаги\n/papers add ТИКЕР — добавить бумагу\n/papers remove ТИКЕР — убрать бумагу"
)

var (
	watchlistTicker   = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,15}$`)
	watchlistIdentity = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
)

type watchlistRequest struct {
	SchemaVersion string `json:"schema_version"`
	ID            string `json:"request_id"`
	Action        string `json:"action"`
	Symbol        string `json:"symbol"`
}

type watchlistReply struct {
	SchemaVersion string `json:"schema_version"`
	Status        string `json:"status"`
	Revision      *int64 `json:"revision"`
	More          bool   `json:"more,omitempty"`
	Securities    []struct {
		Symbol     string `json:"symbol"`
		SecurityID string `json:"security_id"`
	} `json:"securities"`
}

type watchlistFailure string

func (e watchlistFailure) Error() string { return string(e) }

func watchlistButton() telegramButton {
	return telegramButton{Text: "Список наблюдения", CallbackData: watchlistOpenCallback}
}

func (c *PortfolioCommands) handleWatchlistCommand(ctx context.Context, args []string, messageID int64) error {
	if len(args) == 0 {
		return c.sendWatchlist(ctx, 0, watchlistView{}, nil)
	}
	action := args[0]
	if action == "available" && len(args) == 1 {
		return c.sendWatchlist(ctx, 0, watchlistView{action: "add"}, nil)
	}
	if len(args) != 2 || !watchlistTicker.MatchString(strings.ToUpper(args[1])) {
		return c.telegram.Send(ctx, watchlistHelp)
	}
	symbol := strings.ToUpper(args[1])
	switch action {
	case "available":
		return c.sendWatchlist(ctx, 0, watchlistView{action: "add", prefix: symbol}, nil)
	case "add", "remove":
	default:
		return c.telegram.Send(ctx, watchlistHelp)
	}
	if messageID <= 0 {
		return errors.New("Telegram watchlist request has no message identifier")
	}
	request := watchlistRequest{SchemaVersion: "1.0", ID: c.researchRequestID(fmt.Sprintf("watchlist:message:%d", messageID)),
		Action: action, Symbol: symbol}
	return c.sendWatchlist(ctx, 0, watchlistView{}, &request)
}

func (c *PortfolioCommands) sendWatchlist(ctx context.Context, messageID int64, view watchlistView, change *watchlistRequest) error {
	list, err := c.research.requestWatchlist(ctx, view.action == "add", view.prefix, change)
	if err != nil {
		text := "Список наблюдения сейчас недоступен."
		rows := [][]telegramButton{{watchlistButton()}}
		switch {
		case errors.Is(err, watchlistFailure("security_unavailable")):
			text = "Для " + change.Symbol + " нет однозначной записи в реестре или нужных архивных данных."
			rows = append(rows, []telegramButton{{Text: "Добавить другую бумагу", CallbackData: watchlistAvailableCallback}})
		case errors.Is(err, watchlistFailure("watchlist_full")):
			text = "Достигнут лимит в 30 бумаг с учётом позиций PAPER. Освободите место в списке наблюдения."
		default:
			slog.Warn("Telegram watchlist request failed", "error", err)
			if change != nil {
				text = "Изменение пока не подтверждено. Проверьте текущий список."
			}
		}
		return c.showScreen(ctx, messageID, text, rows)
	}
	symbols := make([]string, len(list.Securities))
	for i, entry := range list.Securities {
		symbols[i] = entry.Symbol
	}
	if view.action != "" {
		return c.showWatchlistPicker(ctx, messageID, view, symbols, list.More)
	}
	title := "Список наблюдения TradingAgents"
	switch list.Status {
	case "added":
		title = change.Symbol + " добавлена в список наблюдения."
	case "removed":
		title = change.Symbol + " убрана из списка наблюдения."
	case "unchanged":
		if change.Action == "add" {
			title = change.Symbol + " уже в списке наблюдения."
		} else {
			title = change.Symbol + " уже отсутствует в списке наблюдения."
		}
	case "replayed":
		title = "Эта команда уже обработана. Текущий список наблюдения"
	}
	content := "Список пуст."
	rows := [][]telegramButton{{{Text: "Добавить бумагу", CallbackData: watchlistAvailableCallback, Style: "primary"}}}
	if len(symbols) > 0 {
		content = strings.Join(symbols, ", ")
		rows[0] = append(rows[0], telegramButton{Text: "Убрать из списка", CallbackData: (watchlistView{action: "remove"}).callback()})
	}
	return c.showScreen(ctx, messageID, title+"\n\n"+content, rows)
}

func (c *researchClient) requestWatchlist(ctx context.Context, available bool, prefix string, change *watchlistRequest) (watchlistReply, error) {
	endpoint := c.endpoint
	endpoint.Path = watchlistPath
	method := http.MethodGet
	var body []byte
	if available {
		endpoint.Path += "/available"
		if prefix != "" {
			endpoint.RawQuery = url.Values{"prefix": {prefix}}.Encode()
		}
	}
	if change != nil {
		method = http.MethodPost
		var err error
		body, err = json.Marshal(change)
		if err != nil {
			return watchlistReply{}, errors.New("cannot encode watchlist request")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return watchlistReply{}, errors.New("cannot build watchlist request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.refreshToken)
	if change != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return watchlistReply{}, errors.New("watchlist transport failed")
	}
	defer resp.Body.Close()
	raw, err := readBoundedBody(resp.Body, 8<<10)
	if err != nil {
		return watchlistReply{}, errors.New("watchlist response could not be read")
	}
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Code string `json:"error"`
		}
		if change != nil && json.Unmarshal(raw, &failure) == nil &&
			((resp.StatusCode == http.StatusUnprocessableEntity && failure.Code == "security_unavailable") ||
				(resp.StatusCode == http.StatusConflict && failure.Code == "watchlist_full")) {
			return watchlistReply{}, watchlistFailure(failure.Code)
		}
		return watchlistReply{}, fmt.Errorf("watchlist request returned HTTP %d", resp.StatusCode)
	}
	var list watchlistReply
	if !decodeResearchJSON(raw, &list) || !list.valid(available, change) {
		return watchlistReply{}, errors.New("watchlist response was invalid")
	}
	return list, nil
}

func (list watchlistReply) valid(available bool, change *watchlistRequest) bool {
	if list.SchemaVersion != "1.0" || list.Revision == nil || *list.Revision < 0 ||
		list.Securities == nil || len(list.Securities) > 30 || (list.More && (!available || len(list.Securities) != 30)) {
		return false
	}
	ids := make(map[string]bool, len(list.Securities))
	previous := ""
	var present bool
	for _, entry := range list.Securities {
		if !watchlistTicker.MatchString(entry.Symbol) || !watchlistIdentity.MatchString(entry.SecurityID) ||
			entry.Symbol <= previous || ids[entry.SecurityID] {
			return false
		}
		previous = entry.Symbol
		ids[entry.SecurityID] = true
		present = present || (change != nil && entry.Symbol == change.Symbol)
	}
	switch {
	case available:
		return list.Status == "available"
	case change == nil:
		return list.Status == "ready"
	case list.Status == "replayed":
		return true
	case change.Action == "add":
		return present && (list.Status == "added" || list.Status == "unchanged")
	default:
		return !present && (list.Status == "removed" || list.Status == "unchanged")
	}
}
