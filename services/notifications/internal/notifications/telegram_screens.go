package notifications

import (
	"context"
	"errors"
)

var (
	errMessageUnchanged   = errors.New("Telegram message is already up to date")
	errMessageNotEditable = errors.New("Telegram message can no longer be edited")
)

func menuButton(text, action string) telegramButton {
	return telegramButton{Text: text, CallbackData: menuCallbackPrefix + action}
}

func (c *PortfolioCommands) showScreen(ctx context.Context, messageID int64, text string, rows [][]telegramButton) error {
	rows = append(rows, []telegramButton{menuButton("В меню", "help")})
	return c.telegram.showScreen(ctx, messageID, text, rows)
}

func (t *Telegram) showScreen(ctx context.Context, messageID int64, text string, rows [][]telegramButton) error {
	var keyboard *telegramKeyboard
	if len(rows) != 0 {
		keyboard = &telegramKeyboard{Rows: rows}
	}
	if messageID > 0 {
		editKeyboard := keyboard
		if editKeyboard == nil {
			editKeyboard = &telegramKeyboard{Rows: [][]telegramButton{}}
		}
		err := t.editScreen(ctx, messageID, text, editKeyboard)
		switch {
		case errors.Is(err, errMessageUnchanged):
			return nil
		case !errors.Is(err, errMessageNotEditable):
			return err
		}
	}
	if keyboard == nil {
		return t.Send(ctx, text)
	}
	return t.sendMessageWithPreview(ctx, text, keyboard, true)
}

func (t *Telegram) editScreen(ctx context.Context, messageID int64, text string, keyboard *telegramKeyboard) error {
	payload := struct {
		ChatID    int64                  `json:"chat_id"`
		MessageID int64                  `json:"message_id"`
		Text      string                 `json:"text"`
		Keyboard  *telegramKeyboard      `json:"reply_markup"`
		Preview   telegramPreviewOptions `json:"link_preview_options"`
	}{t.chatID, messageID, text, keyboard, telegramPreviewOptions{IsDisabled: true}}
	var result struct {
		MessageID int64                 `json:"message_id"`
		Chat      analyticsTelegramChat `json:"chat"`
	}
	if err := t.commandRequest(ctx, "editMessageText", payload, maxTelegramResponse, &result); err != nil {
		return err
	}
	if result.MessageID != messageID || result.Chat.ID != t.chatID || result.Chat.Type != "private" {
		return errors.New("Telegram did not confirm the requested message edit")
	}
	return nil
}
