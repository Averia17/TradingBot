package notifications

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultPortfolioPeriod = "30d"
	maxCachedReports       = 8
	maxUpdateResponse      = 512 << 10
	commandBatchSize       = 10
)

type PortfolioCommands struct {
	telegram        *Telegram
	analytics       *portfolioClient
	research        *researchClient
	phantomReview   string
	trading         *tradeControlClient
	health          *healthChecks
	ownerID         int64
	cache           [maxCachedReports]cachedPortfolio
	nextCache       int
	researchMu      sync.Mutex
	researchReports [2]cachedResearch
}

type cachedPortfolio struct {
	key    string
	report portfolioReport
}

func NewPortfolioCommands(telegram *Telegram, analyticsURL, owner string) (*PortfolioCommands, error) {
	var analytics *portfolioClient
	if analyticsURL != "" {
		var err error
		analytics, err = newPortfolioClient(analyticsURL)
		if err != nil {
			return nil, err
		}
	}
	id, err := strconv.ParseInt(owner, 10, 64)
	if err != nil || id <= 0 {
		return nil, errors.New("TRADINGBOT_TELEGRAM_OWNER_USER_ID must contain a positive numeric user ID")
	}
	if telegram == nil {
		return nil, errors.New("Telegram is required for portfolio commands")
	}
	return &PortfolioCommands{telegram: telegram, analytics: analytics, ownerID: id}, nil
}

type analyticsTelegramUser struct {
	ID    int64 `json:"id"`
	IsBot bool  `json:"is_bot"`
}

type analyticsTelegramChat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type analyticsTelegramUpdate struct {
	ID      int64 `json:"update_id"`
	Message *struct {
		ID   int64                 `json:"message_id"`
		From analyticsTelegramUser `json:"from"`
		Chat analyticsTelegramChat `json:"chat"`
		Text string                `json:"text"`
	} `json:"message"`
	Callback *struct {
		ID      string                `json:"id"`
		From    analyticsTelegramUser `json:"from"`
		Message *struct {
			Chat analyticsTelegramChat `json:"chat"`
		} `json:"message"`
		Data string `json:"data"`
	} `json:"callback_query"`
}

// Run holds one long poll for the bot until shutdown. Telegram confirms the
// previous batch when the next request supplies its offset.
func (c *PortfolioCommands) Run(ctx context.Context) {
	var workers sync.WaitGroup
	defer workers.Wait()
	if c.trading != nil {
		workers.Go(func() { c.pollTradeReviews(ctx) })
	}
	if c.refreshEnabled() {
		workers.Go(func() { c.pollResearchNotifications(ctx) })
	}
	slog.Info("polling Telegram for owner commands")
	var offset int64
	backoff := 2 * time.Second
	for ctx.Err() == nil {
		if err := c.poll(ctx, &offset); err == nil {
			backoff = 2 * time.Second
		} else if ctx.Err() == nil {
			slog.Warn("Telegram command poll failed", "error", err)
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
			backoff = min(backoff*2, 30*time.Second)
		}
	}
}

func (c *PortfolioCommands) poll(ctx context.Context, offset *int64) error {
	request := struct {
		Offset  int64    `json:"offset"`
		Timeout int      `json:"timeout"`
		Limit   int      `json:"limit"`
		Types   []string `json:"allowed_updates"`
	}{*offset, 5, commandBatchSize, []string{"message", "callback_query"}}
	var updates []analyticsTelegramUpdate
	if err := c.telegram.commandRequest(ctx, "getUpdates", request, maxUpdateResponse, &updates); err != nil {
		return err
	}
	if updates == nil || len(updates) > commandBatchSize {
		return errors.New("Telegram update batch was invalid")
	}
	if len(updates) == 0 {
		// The previous offset is now confirmed. After a week without new
		// updates Telegram can choose a fresh random identifier.
		*offset = 0
		return nil
	}
	for _, update := range updates {
		if update.ID <= 0 || update.ID == math.MaxInt64 {
			return errors.New("Telegram delivered an invalid update identifier")
		}
	}
	slices.SortFunc(updates, func(a, b analyticsTelegramUpdate) int { return cmp.Compare(a.ID, b.ID) })
	for _, update := range updates {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if update.ID < *offset {
			continue
		}
		if err := c.handleUpdate(ctx, update); err != nil && ctx.Err() == nil {
			// A response may already have reached Telegram. Avoid a blind
			// resend on an ambiguous result.
			slog.Warn("Telegram command response failed", "update_id", update.ID, "error", err)
		}
		*offset = update.ID + 1
	}
	return nil
}

func (c *PortfolioCommands) handleUpdate(ctx context.Context, update analyticsTelegramUpdate) error {
	if m := update.Message; m != nil && c.isOwner(m.From, m.Chat) {
		return c.handleCommand(ctx, m.Text, m.ID)
	}
	if q := update.Callback; q != nil && q.Message != nil && c.isOwner(q.From, q.Message.Chat) {
		return c.handleCallback(ctx, q.ID, q.Data)
	}
	return nil
}

func (c *PortfolioCommands) isOwner(user analyticsTelegramUser, chat analyticsTelegramChat) bool {
	return !user.IsBot && user.ID == c.ownerID && chat.ID == c.telegram.chatID && chat.Type == "private"
}

const portfolioHelp = "/portfolio — сводка PAPER-портфеля\n/portfolio positions — открытые позиции\n/portfolio performance [7d|30d|all] — доходность (по умолчанию 30d)"

func (c *PortfolioCommands) handlePortfolioCommand(ctx context.Context, args []string) error {
	view, period := "portfolio", defaultPortfolioPeriod
	switch {
	case len(args) == 0:
	case args[0] == "positions" && len(args) == 1:
		view = "positions"
	case args[0] == "performance" && len(args) <= 2:
		view = "performance"
		if len(args) == 2 {
			period = args[1]
		}
	default:
		return c.telegram.Send(ctx, portfolioHelp)
	}
	if period != "7d" && period != "30d" && period != "all" {
		return c.telegram.Send(ctx, portfolioHelp)
	}
	if c.analytics == nil {
		return c.sendPortfolioUnavailable(ctx, view, "Отчёт PAPER сейчас недоступен. Для бота не настроен источник Portfolio Analytics.")
	}
	report, err := c.analytics.fetch(ctx, period)
	if errors.Is(err, errPortfolioHistoryMissing) {
		return c.sendPortfolioUnavailable(ctx, view, "В Portfolio Analytics пока нет истории счёта PAPER. Проверьте выбранный счёт и поток событий Accounts через /health.")
	}
	if err != nil {
		slog.Warn("paper portfolio report unavailable", "error", err)
		return c.sendPortfolioUnavailable(ctx, view, "Отчёт PAPER сейчас недоступен. Проверьте Portfolio Analytics через /health.")
	}
	sum := sha256.Sum256([]byte(report.ID))
	key := base64.RawURLEncoding.EncodeToString(sum[:12])
	c.cache[c.nextCache] = cachedPortfolio{key: key, report: report}
	c.nextCache = (c.nextCache + 1) % maxCachedReports
	return c.sendView(ctx, view, 0, key, report)
}

func (c *PortfolioCommands) handleCallback(ctx context.Context, id, data string) error {
	if id == "" {
		return nil
	}
	if c.trading != nil && strings.HasPrefix(data, "trade:") {
		return c.handleTradingCallback(ctx, id, data)
	}
	if c.refreshEnabled() && (data == watchlistOpenCallback || data == watchlistAvailableCallback) {
		c.acknowledgeCallback(ctx, id)
		return c.sendWatchlist(ctx, data == watchlistAvailableCallback, "", nil)
	}
	if c.research != nil && strings.HasPrefix(data, "research:") {
		return c.handleResearchCallback(ctx, id, data)
	}
	parts := strings.Split(data, ":")
	if len(parts) != 4 || parts[0] != "report" {
		return nil
	}
	page, err := strconv.Atoi(parts[3])
	if err != nil || page < 0 {
		return nil
	}
	for _, entry := range c.cache {
		if entry.key == "" || entry.key != parts[1] || !entry.report.hasPage(parts[2], page) {
			continue
		}
		c.acknowledgeCallback(ctx, id)
		return c.sendView(ctx, parts[2], page, entry.key, entry.report)
	}
	return c.answerCallback(ctx, id, "Отчёт устарел. Откройте /portfolio.")
}

func (c *PortfolioCommands) acknowledgeCallback(ctx context.Context, id string) {
	// A failed acknowledgement does not prevent the report reply.
	if err := c.answerCallback(ctx, id, ""); err != nil && ctx.Err() == nil {
		slog.Warn("Telegram button acknowledgement failed", "error", err)
	}
}

func (c *PortfolioCommands) answerCallback(ctx context.Context, id, text string) error {
	request := struct {
		ID   string `json:"callback_query_id"`
		Text string `json:"text,omitempty"`
	}{id, text}
	var confirmed bool
	if err := c.telegram.commandRequest(ctx, "answerCallbackQuery", request, maxTelegramResponse, &confirmed); err != nil {
		return err
	}
	if !confirmed {
		return errors.New("Telegram did not confirm the button acknowledgement")
	}
	return nil
}

func (c *PortfolioCommands) sendView(ctx context.Context, view string, page int, key string, report portfolioReport) error {
	button := func(text, target string, targetPage int) telegramButton {
		return telegramButton{Text: text, CallbackData: fmt.Sprintf("report:%s:%s:%d", key, target, targetPage)}
	}
	var content string
	var rows [][]telegramButton
	switch view {
	case "portfolio":
		content = portfolioSummary(report)
		rows = [][]telegramButton{{button("Позиции", "positions", 0), button("Доходность", "performance", 0)}}
		if c.research != nil {
			rows = append(rows, []telegramButton{c.portfolioResearchButton()})
		}
	case "performance":
		content = portfolioPerformance(report)
		rows = [][]telegramButton{{button("Сводка", "portfolio", 0)}}
	case "positions":
		content = positionPage(report, page)
		var nav []telegramButton
		if page > 0 {
			nav = append(nav, button("Назад", "positions", page-1))
		}
		if page+1 < report.positionPageCount() {
			nav = append(nav, button("Дальше", "positions", page+1))
		}
		if len(nav) > 0 {
			rows = append(rows, nav)
		}
		rows = append(rows, []telegramButton{button("Сводка", "portfolio", 0)})
	}
	return c.telegram.sendMessage(ctx, content, &telegramKeyboard{Rows: rows})
}

func (c *PortfolioCommands) sendPortfolioUnavailable(ctx context.Context, view, message string) error {
	if c.research != nil && view == "portfolio" {
		return c.telegram.sendMessage(ctx, message, &telegramKeyboard{Rows: [][]telegramButton{{c.portfolioResearchButton()}}})
	}
	return c.telegram.Send(ctx, message)
}
