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
			return c.sendHelp(ctx, 0)
		}
		if command == "/help" && len(args) == 1 && args[0] == "commands" {
			return c.sendCommandReference(ctx, 0)
		}
	case "/clear":
		if c.telegram.chatMessages != nil && len(args) == 0 {
			return c.sendClearChatPrompt(ctx)
		}
	case "/portfolio":
		return c.handlePortfolioCommand(ctx, args)
	case "/positions", "/performance":
		return c.handlePortfolioCommand(ctx, append([]string{command[1:]}, args...))
	case "/research":
		if c.research != nil {
			return c.handleResearchCommand(ctx, args, messageID)
		}
	case "/research_report":
		if c.research != nil {
			return c.handleResearchReportCommand(ctx, args)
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
			return c.sendHealth(ctx, 0, false)
		}
		if len(args) == 1 && args[0] == "details" {
			return c.sendHealth(ctx, 0, true)
		}
	case "/trade":
		if c.phantomReview != "" && len(args) == 0 {
			return c.sendTradingScreen(ctx, 0)
		}
		if c.trading != nil {
			return c.handleTradingCommand(ctx, args, messageID)
		}
	}
	return nil
}

func (c *PortfolioCommands) handleResearchCommand(ctx context.Context, args []string, messageID int64) error {
	switch {
	case len(args) > 0 && args[0] == "report":
		return c.handleResearchReportCommand(ctx, args[1:])
	case len(args) != 0:
		return c.telegram.Send(ctx, c.researchHelp())
	case !c.refreshEnabled():
		return c.sendResearch(ctx, 0, "")
	case messageID <= 0:
		return errors.New("Telegram research request has no message identifier")
	default:
		return c.startResearch(ctx, 0, fmt.Sprintf("message:%d", messageID))
	}
}

func (c *PortfolioCommands) handleResearchReportCommand(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return c.sendResearch(ctx, 0, "")
	}
	if len(args) == 1 {
		symbol := strings.ToUpper(args[0])
		if watchlistTicker.MatchString(symbol) {
			return c.sendResearch(ctx, 0, symbol)
		}
	}
	return c.telegram.Send(ctx, "Укажите один тикер, например /research_report NVDA. Для сводки отправьте /research_report.")
}

func (c *PortfolioCommands) researchHelp() string {
	const report = "/research_report — сохранённый отчёт TradingAgents (также /research report)\n" +
		"/research_report ТИКЕР — результат по одной бумаге из сохранённого отчёта"
	if c.refreshEnabled() {
		return "/research — запустить анализ TradingAgents\n" + report
	}
	return report + "\n/research — открыть сохранённый отчёт"
}

func (c *PortfolioCommands) sendCommandReference(ctx context.Context, messageID int64) error {
	sections := []string{"Команды TradingBot", "/help — открыть меню (также /start)"}
	if c.telegram.chatMessages != nil {
		sections = append(sections, "/clear — очистить недавние сообщения бота в этом чате")
	}
	if c.analytics != nil {
		sections = append(sections, portfolioHelp+"\nТакже работают /positions и /performance [7d|30d|all].")
	}
	if c.research != nil {
		sections = append(sections, c.researchHelp())
		if c.refreshEnabled() {
			sections = append(sections, watchlistHelp+"\nТакже работают /paper_add ТИКЕР и /paper_remove ТИКЕР.")
		}
	}
	if c.health != nil {
		sections = append(sections, "/health — проверить состояние сервисов (также /healthcheck)\n/health details — показать все проверки")
	}
	if c.phantomReview != "" {
		sections = append(sections, "/trade — открыть страницу проверки сделки в Phantom")
	}
	if c.trading != nil {
		sections = append(sections, tradingHelp)
	}
	return c.showScreen(ctx, messageID, strings.Join(sections, "\n\n"), nil)
}
