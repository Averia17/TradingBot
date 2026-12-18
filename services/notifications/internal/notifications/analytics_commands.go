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
	healthReport    cachedHealthReport
	ownerID         int64
	cache           [maxCachedReports]cachedPortfolio
	nextCache       int
	researchMu      sync.Mutex
	researchReports [3]cachedResearch
	jupiterResearch *researchClient
	jupiterPrimary  bool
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
		ID      int64                 `json:"message_id"`
		From    analyticsTelegramUser `json:"from"`
		Chat    analyticsTelegramChat `json:"chat"`
		Text    string                `json:"text"`
		ReplyTo *struct {
			From analyticsTelegramUser `json:"from"`
			Text string                `json:"text"`
		} `json:"reply_to_message"`
	} `json:"message"`
	Callback *struct {
		ID      string                `json:"id"`
		From    analyticsTelegramUser `json:"from"`
		Message *struct {
			ID   int64                 `json:"message_id"`
			Chat analyticsTelegramChat `json:"chat"`
			Text string                `json:"text"`
		} `json:"message"`
		Data string `json:"data"`
	} `json:"callback_query"`
}

// Run holds one long poll for the bot until shutdown. Telegram confirms the
// previous batch when the next request supplies its offset.
func (c *PortfolioCommands) Run(ctx context.Context) {
	var workers sync.WaitGroup
	defer workers.Wait()
	workers.Go(func() { c.syncCommandMenu(ctx) })
	if c.trading != nil {
		workers.Go(func() { c.pollTradeReviews(ctx) })
	}
	if c.health != nil {
		for _, target := range c.health.targets {
			if target.Alert {
				workers.Go(func() { c.monitorHealth(ctx, target) })
			}
		}
	}
	if c.refreshEnabled() && c.research.receipts != nil {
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
		if c.refreshEnabled() && m.ReplyTo != nil && m.ReplyTo.Text == watchlistSearchPrompt &&
			m.ReplyTo.From.IsBot && strconv.FormatInt(m.ReplyTo.From.ID, 10) == c.telegram.botID &&
			!strings.HasPrefix(strings.TrimSpace(m.Text), "/") {
			return c.searchWatchlist(ctx, m.Text)
		}
		return c.handleCommand(ctx, m.Text, m.ID)
	}
	if q := update.Callback; q != nil && q.Message != nil && c.isOwner(q.From, q.Message.Chat) {
		return c.handleCallback(ctx, q.ID, q.Data, q.Message.ID, q.Message.Text)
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
	return c.openPortfolio(ctx, 0, view, period)
}

func (c *PortfolioCommands) openPortfolio(ctx context.Context, messageID int64, view, period string) error {
	if c.analytics == nil {
		return c.sendPortfolioUnavailable(ctx, messageID, view, period, "Источник данных для PAPER-портфеля не настроен.")
	}
	report, err := c.analytics.fetch(ctx, period)
	if errors.Is(err, errPortfolioHistoryMissing) {
		return c.sendPortfolioUnavailable(ctx, messageID, view, period, "В Portfolio Analytics пока нет истории счёта PAPER. Проверьте счёт и поток событий Accounts.")
	}
	if err != nil {
		slog.Warn("paper portfolio report unavailable", "error", err)
		return c.sendPortfolioUnavailable(ctx, messageID, view, period, "Отчёт PAPER сейчас недоступен.")
	}
	sum := sha256.Sum256([]byte(report.ID + "\n" + period))
	key := base64.RawURLEncoding.EncodeToString(sum[:12])
	c.cache[c.nextCache] = cachedPortfolio{key: key, report: report}
	c.nextCache = (c.nextCache + 1) % maxCachedReports
	return c.sendView(ctx, messageID, view, 0, key, report)
}

func (c *PortfolioCommands) handleCallback(ctx context.Context, id, data string, messageID int64, messageText string) error {
	if id == "" {
		return nil
	}
	if action, ok := strings.CutPrefix(data, menuCallbackPrefix); ok {
		return c.handleMenuCallback(ctx, id, action, messageID, messageText)
	}
	if page, ok := strings.CutPrefix(data, "health-page:"); ok && c.health != nil {
		return c.handleHealthPage(ctx, id, page, messageID)
	}
	if c.trading != nil && strings.HasPrefix(data, "trade:") {
		return c.handleTradingCallback(ctx, id, data, messageID, messageText)
	}
	if c.refreshEnabled() && strings.HasPrefix(data, "papers:") {
		return c.handleWatchlistCallback(ctx, id, data, messageID)
	}
	if c.research != nil && strings.HasPrefix(data, "research:") {
		return c.handleResearchCallback(ctx, id, data, messageID)
	}
	if c.jupiterResearch != nil && strings.HasPrefix(data, "research:"+jupiterResearchKeyPrefix) {
		return c.handleResearchNavigation(ctx, id, data, messageID)
	}
	if period, ok := strings.CutPrefix(data, "period:"); ok && c.analytics != nil &&
		(period == "7d" || period == "30d" || period == "all") {
		c.acknowledgeCallback(ctx, id, "Загружаю доходность…")
		return c.openPortfolio(ctx, messageID, "performance", period)
	}
	parts := strings.Split(data, ":")
	if len(parts) != 4 || parts[0] != "report" {
		return c.answerCallback(ctx, id, "Кнопка устарела. Откройте /start.")
	}
	page, err := strconv.Atoi(parts[3])
	if err != nil || page < 0 {
		return c.answerCallback(ctx, id, "Страница недоступна.")
	}
	for _, entry := range c.cache {
		if entry.key == "" || entry.key != parts[1] || !entry.report.hasPage(parts[2], page) {
			continue
		}
		c.acknowledgeCallback(ctx, id, "")
		return c.sendView(ctx, messageID, parts[2], page, entry.key, entry.report)
	}
	c.acknowledgeCallback(ctx, id, "")
	return c.showScreen(ctx, messageID, "Этот отчёт устарел. Откройте свежий отчёт.", [][]telegramButton{{menuButton("Открыть портфель", "portfolio")}})
}

func (c *PortfolioCommands) acknowledgeCallback(ctx context.Context, id, feedback string) {
	// A failed acknowledgement does not prevent the report reply.
	if err := c.answerCallback(ctx, id, feedback); err != nil && ctx.Err() == nil {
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

func (c *PortfolioCommands) sendView(ctx context.Context, messageID int64, view string, page int, key string, report portfolioReport) error {
	button := func(text, target string, targetPage int) telegramButton {
		return telegramButton{Text: text, CallbackData: fmt.Sprintf("report:%s:%s:%d", key, target, targetPage)}
	}
	var content string
	var rows [][]telegramButton
	switch view {
	case "portfolio":
		content = portfolioSummary(report)
		rows = [][]telegramButton{{button("Позиции", "positions", 0), button("Доходность", "performance", 0)}}
		details := []telegramButton{button("Детали счёта", "account", 0)}
		if c.research != nil {
			details = append(details, researchOpenButton())
		}
		rows = append(rows, details)
	case "account":
		content = portfolioAccountDetails(report)
		rows = [][]telegramButton{{button("К сводке", "portfolio", 0)}}
	case "performance":
		content = portfolioPerformance(report)
		rows = [][]telegramButton{
			performancePeriods(report.Performance.Period),
			{button("Детали расчёта", "performance_details", 0), button("К сводке", "portfolio", 0)},
		}
	case "performance_details":
		content = portfolioPerformanceDetails(report)
		rows = [][]telegramButton{{button("К доходности", "performance", 0)}}
	case "positions":
		content = positionPage(report, page)
		var nav []telegramButton
		if page > 0 {
			nav = append(nav, button("← Предыдущая", "positions", page-1))
		}
		if page+1 < report.positionPageCount() {
			nav = append(nav, button("Следующая →", "positions", page+1))
		}
		if len(nav) > 0 {
			rows = append(rows, nav)
		}
		rows = append(rows, []telegramButton{button("К сводке", "portfolio", 0)})
	}
	return c.showScreen(ctx, messageID, content, rows)
}

func performancePeriods(selected string) []telegramButton {
	return []telegramButton{
		periodButton("7 дней", "7d", selected),
		periodButton("30 дней", "30d", selected),
		periodButton("Всё время", "all", selected),
	}
}

func periodButton(label, period, selected string) telegramButton {
	button := telegramButton{Text: label, CallbackData: "period:" + period}
	if period == selected {
		button.Text = "✓ " + label
		button.Style = "primary"
	}
	return button
}

func (c *PortfolioCommands) sendPortfolioUnavailable(ctx context.Context, messageID int64, view, period, message string) error {
	var rows [][]telegramButton
	if c.analytics != nil && view == "performance" {
		rows = append(rows, performancePeriods(period))
	}
	if c.research != nil && view == "portfolio" {
		rows = append(rows, []telegramButton{researchOpenButton()})
	}
	if c.health != nil {
		rows = append(rows, []telegramButton{menuButton("Состояние системы", "health")})
	}
	return c.showScreen(ctx, messageID, message, rows)
}
