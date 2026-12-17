package notifications

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	clearChatPrompt = "Очистить чат? Удалю учтённые сообщения бота за последние 48 часов, отправленные до этой карточки. Для полной очистки используйте «Очистить историю» в Telegram."
	clearChatBatch  = 100
)

// ConfigureChatCleanup enables tracking before the bot starts sending messages.
func (c *PortfolioCommands) ConfigureChatCleanup(receipts *DeliveryReceipts) error {
	if receipts == nil || receipts.destination != c.telegram.destination() {
		return errors.New("Telegram chat cleanup requires a notification database for this bot and chat")
	}
	c.telegram.chatMessages = receipts
	return nil
}

func (r *DeliveryReceipts) rememberChatMessage(ctx context.Context, id, date int64) {
	if date <= 0 {
		slog.Warn("Telegram message date missing", "message_id", id)
		return
	}
	// Tracking is independent of delivery acknowledgement. A failed insert must
	// not cause another send of a message that Telegram already confirmed.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer cancel()
	_, err := r.pool.Exec(ctx, `WITH expired AS (
		DELETE FROM notification_telegram_chat_messages
		WHERE destination = $1 AND sent_at <= statement_timestamp() - interval '48 hours'
	)
	INSERT INTO notification_telegram_chat_messages (destination, message_id, sent_at)
	VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, r.destination, id, time.Unix(date, 0))
	if err != nil {
		slog.Warn("Could not track Telegram chat message", "message_id", id)
	}
}

func (r *DeliveryReceipts) chatMessageIDs(ctx context.Context, after, before int64) ([]int64, error) {
	rows, err := r.pool.Query(ctx, `SELECT message_id FROM notification_telegram_chat_messages
		WHERE destination = $1 AND message_id > $2 AND message_id < $3
		  AND sent_at > statement_timestamp() - interval '48 hours'
		ORDER BY message_id LIMIT $4`, r.destination, after, before, clearChatBatch)
	if err != nil {
		return nil, errors.New("read Telegram chat messages")
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil {
		return nil, errors.New("read Telegram chat message IDs")
	}
	return ids, nil
}

func (t *Telegram) clearChat(ctx context.Context, before int64) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	var after int64
	for {
		ids, err := t.chatMessages.chatMessageIDs(ctx, after, before)
		if err != nil || len(ids) == 0 {
			return after > 0, err
		}
		request := struct {
			ChatID int64   `json:"chat_id"`
			IDs    []int64 `json:"message_ids"`
		}{t.chatID, ids}
		var confirmed bool
		if err := t.commandRequest(ctx, "deleteMessages", request, maxTelegramResponse, &confirmed); err != nil {
			return false, err
		}
		if !confirmed {
			return false, errors.New("Telegram did not confirm chat message deletion")
		}
		if len(ids) < clearChatBatch {
			return true, nil
		}
		after = ids[len(ids)-1]
	}
}

func (c *PortfolioCommands) sendClearChatPrompt(ctx context.Context) error {
	return c.telegram.showScreen(ctx, 0, clearChatPrompt, [][]telegramButton{{
		menuButton("Очистить", "clear_confirm"), menuButton("Отмена", "help"),
	}})
}

func (c *PortfolioCommands) confirmClearChat(ctx context.Context, messageID int64) error {
	notice := "Очистка чата завершена."
	found, err := c.telegram.clearChat(ctx, messageID)
	if err != nil {
		slog.Warn("Telegram chat cleanup failed", "error", err)
		notice = "Очистка чата не завершилась. Чтобы повторить, откройте /clear."
	} else if !found {
		notice = "Нет сообщений, которые бот может удалить. Для полной очистки используйте «Очистить историю» в Telegram."
	}
	return c.sendMainMenu(ctx, messageID, notice)
}
