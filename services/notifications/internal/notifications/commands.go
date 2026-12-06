package notifications

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

func (c *PortfolioCommands) handleCommand(ctx context.Context, message string, messageID int64) error {
	args := strings.Fields(message)
	if len(args) == 0 {
		return nil
	}
	command, args := args[0], args[1:]
	switch command {
	case "/help", "/start":
		if len(args) == 0 {
			return c.sendHelp(ctx)
		}
	case "/portfolio":
		return c.handlePortfolioCommand(ctx, args)
	case "/positions", "/performance":
		return c.handlePortfolioCommand(ctx, append([]string{command[1:]}, args...))
	case "/research":
		if c.research != nil {
			return c.handleResearchCommand(ctx, args, messageID)
		}
	case "/papers":
		if c.refreshEnabled() {
			return c.handleWatchlistCommand(ctx, args, messageID)
		}
	case "/paper_add", "/paper_remove":
		if c.refreshEnabled() {
			return c.handleWatchlistCommand(ctx, append([]string{strings.TrimPrefix(command, "/paper_")}, args...), messageID)
		}
	case "/health", "/healthcheck":
		if len(args) == 0 {
			return c.sendHealth(ctx)
		}
	case "/trade":
		if c.phantomReview != "" && len(args) == 0 {
			return c.sendPhantomReview(ctx)
		}
		if c.trading != nil {
			return c.handleTradingCommand(ctx, args)
		}
	}
	return nil
}

func (c *PortfolioCommands) handleResearchCommand(ctx context.Context, args []string, messageID int64) error {
	switch {
	case len(args) == 1 && args[0] == "report":
		return c.sendResearch(ctx)
	case len(args) != 0:
		return c.telegram.Send(ctx, c.researchHelp())
	case !c.refreshEnabled():
		return c.sendResearch(ctx)
	case messageID <= 0:
		return errors.New("Telegram research request has no message identifier")
	default:
		return c.startResearch(ctx, fmt.Sprintf("message:%d", messageID))
	}
}

func (c *PortfolioCommands) researchHelp() string {
	const report = "/research report — сохранённый отчёт TradingAgents"
	if c.refreshEnabled() {
		return "/research — запустить анализ TradingAgents\n" + report
	}
	return "/research — сохранённый отчёт TradingAgents (также /research report)"
}

func (c *PortfolioCommands) sendHelp(ctx context.Context) error {
	sections := []string{"Команды TradingBot", "/help — показать справку (также /start)"}
	var keyboard *telegramKeyboard
	if c.analytics != nil {
		sections = append(sections, portfolioHelp+"\nТакже работают /positions и /performance [7d|30d|all].")
	}
	if c.research != nil {
		sections = append(sections, c.researchHelp())
		keyboard = &telegramKeyboard{Rows: [][]telegramButton{{c.portfolioResearchButton()}}}
		if c.refreshEnabled() {
			sections = append(sections, watchlistHelp+"\nТакже работают /paper_add ТИКЕР и /paper_remove ТИКЕР.")
			keyboard.Rows = append(keyboard.Rows, []telegramButton{{Text: "Сохранённые отчёты", CallbackData: researchOpenCallback}, watchlistButton()})
		}
	}
	if c.health != nil {
		sections = append(sections, "/health — проверить состояние сервисов (также /healthcheck)")
	}
	if c.phantomReview != "" {
		sections = append(sections, "/trade — открыть страницу проверки сделки в Phantom")
	}
	if c.trading != nil {
		sections = append(sections, tradingHelp)
	}
	return c.telegram.sendMessage(ctx, strings.Join(sections, "\n\n"), keyboard)
}
