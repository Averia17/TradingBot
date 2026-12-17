package notifications

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

const menuCallbackPrefix = "menu:"

type telegramCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type menuItem struct {
	telegramCommand
	button telegramButton
}

func (c *PortfolioCommands) menuItems() []menuItem {
	items := make([]menuItem, 0, 6)
	if c.research != nil {
		items = append(items, menuItem{telegramCommand{"research_report", "Последний отчёт TradingAgents, можно указать тикер"}, researchOpenButton()})
	}
	if c.health != nil {
		items = append(items, menuItem{telegramCommand{"health", "Проверить состояние системы"},
			telegramButton{Text: "Состояние системы", CallbackData: menuCallbackPrefix + "health"}})
	}
	if c.analytics != nil {
		items = append(items, menuItem{telegramCommand{"portfolio", "Сводка PAPER-портфеля"},
			telegramButton{Text: "PAPER-портфель", CallbackData: menuCallbackPrefix + "portfolio"}})
	}
	if c.refreshEnabled() {
		items = append(items, menuItem{telegramCommand{"papers", "Список наблюдения"}, watchlistButton()})
	}
	if c.phantomReview != "" || c.trading != nil {
		items = append(items, menuItem{telegramCommand{"trade", "Режим торговли и проверка сделки"},
			menuButton("Торговля Jupiter", "trade")})
	}
	if c.telegram.chatMessages != nil {
		items = append(items, menuItem{telegramCommand{"clear", "Очистить недавние сообщения бота"},
			menuButton("Очистить чат", "clear")})
	}
	return items
}

func (c *PortfolioCommands) sendHelp(ctx context.Context, messageID int64) error {
	return c.sendMainMenu(ctx, messageID, "")
}

func (c *PortfolioCommands) sendMainMenu(ctx context.Context, messageID int64, notice string) error {
	actions := c.menuItems()
	if len(actions) == 0 {
		return c.telegram.showScreen(ctx, messageID, "TradingBot\nДоступны /help и /start.", nil)
	}
	var rows [][]telegramButton
	for len(actions) > 0 {
		size := min(2, len(actions))
		row := make([]telegramButton, 0, size)
		for _, action := range actions[:size] {
			row = append(row, action.button)
		}
		rows = append(rows, row)
		actions = actions[size:]
	}
	if c.refreshEnabled() {
		rows = append(rows, []telegramButton{researchRefreshButton()})
	}
	rows = append(rows, []telegramButton{{Text: "Ручные команды", CallbackData: menuCallbackPrefix + "commands"}})
	content := "TradingBot\nВыберите раздел."
	if notice != "" {
		content = notice + "\n\n" + content
	}
	return c.telegram.showScreen(ctx, messageID, content, rows)
}

func (c *PortfolioCommands) handleMenuCallback(ctx context.Context, id, action string, messageID int64, messageText string) error {
	if action == "clear_confirm" {
		if c.telegram.chatMessages == nil || messageID <= 0 || messageText != clearChatPrompt {
			return c.answerCallback(ctx, id, "Откройте /clear, чтобы очистить чат.")
		}
		c.acknowledgeCallback(ctx, id, "Очищаю чат…")
		return c.confirmClearChat(ctx, messageID)
	}
	var feedback string
	switch action {
	case "health", "health_details":
		feedback = "Проверяю сервисы…"
	case "portfolio":
		feedback = "Загружаю портфель…"
	case "trade":
		feedback = "Проверяю режим торговли…"
	}
	c.acknowledgeCallback(ctx, id, feedback)
	switch action {
	case "health", "health_details":
		if c.health != nil {
			return c.sendHealth(ctx, messageID, action == "health_details")
		}
	case "portfolio":
		if c.analytics != nil {
			return c.openPortfolio(ctx, messageID, "portfolio", defaultPortfolioPeriod)
		}
	case "trade":
		if c.trading != nil || c.phantomReview != "" {
			return c.sendTradingScreen(ctx, messageID)
		}
	case "help":
		return c.sendHelp(ctx, messageID)
	case "commands":
		return c.sendCommandReference(ctx, messageID)
	case "clear":
		if c.telegram.chatMessages != nil {
			return c.sendClearChatPrompt(ctx)
		}
	}
	return c.showScreen(ctx, messageID, "Действие сейчас недоступно.", nil)
}

func (c *PortfolioCommands) syncCommandMenu(ctx context.Context) {
	items := c.menuItems()
	commands := make([]telegramCommand, 0, len(items)+1)
	for _, item := range items {
		commands = append(commands, item.telegramCommand)
	}
	commands = append(commands, telegramCommand{"help", "Открыть меню TradingBot"})
	for ctx.Err() == nil {
		err := c.telegram.setCommandMenu(ctx, commands)
		if err == nil || ctx.Err() != nil {
			return
		}
		slog.Warn("Telegram command menu unavailable", "error", err)
		timer := time.NewTimer(30 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
}

func (t *Telegram) setCommandMenu(ctx context.Context, commands []telegramCommand) error {
	type commandScope struct {
		Type   string `json:"type"`
		ChatID int64  `json:"chat_id"`
	}
	request := struct {
		Scope    commandScope      `json:"scope"`
		Commands []telegramCommand `json:"commands"`
	}{commandScope{Type: "chat", ChatID: t.chatID}, commands}
	var confirmed bool
	if err := t.commandRequest(ctx, "setMyCommands", request, maxTelegramResponse, &confirmed); err != nil {
		return err
	}
	if !confirmed {
		return errors.New("Telegram did not confirm the command list")
	}
	type menuButton struct {
		Type string `json:"type"`
	}
	menu := struct {
		ChatID int64      `json:"chat_id"`
		Button menuButton `json:"menu_button"`
	}{t.chatID, menuButton{Type: "commands"}}
	confirmed = false
	if err := t.commandRequest(ctx, "setChatMenuButton", menu, maxTelegramResponse, &confirmed); err != nil {
		return err
	}
	if !confirmed {
		return errors.New("Telegram did not confirm the command menu")
	}
	return nil
}
