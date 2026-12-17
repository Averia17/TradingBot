package tests

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"tradingbot/notifications/internal/notifications"
)

func TestTelegramChatCleanup(t *testing.T) {
	if os.Getenv("TRADINGBOT_TEST_DATABASE_URL") == "" {
		t.Skip("set TRADINGBOT_TEST_DATABASE_URL to test Telegram chat cleanup across restarts")
	}
	t.Run("success", func(t *testing.T) {
		bot, stub := telegramCommands(t)
		stub.nextMessageID.Store(1000)
		dsn := notificationTestDatabase(t, t.Context())
		newCleanupCommands(t, bot, dsn)

		stub.messageDate.Store(time.Now().Add(-49 * time.Hour).Unix())
		sendChatAlert(t, t.Context(), bot, stub, "Старый алерт")
		var want []int64
		for i := 0; i < 101; i++ {
			alert := sendChatAlert(t, t.Context(), bot, stub, "Недавний алерт")
			want = append(want, alert.MessageID)
		}

		bot, err := notifications.NewTelegram(fakeToken, fmt.Sprint(chatID))
		if err != nil {
			t.Fatal(err)
		}
		ctx := runCommands(t, newCleanupCommands(t, bot, dsn))
		waitFor(t, ctx, stub.menuSet.Load)
		if commands := <-stub.menus; !slices.Contains(commands, "clear") {
			t.Fatalf("Telegram commands omitted clear: %v", commands)
		}
		stub.command(1, ownerID, "/start")
		menu := reply(t, ctx, stub)
		want = append(want, menu.MessageID)
		stub.clickCard(2, ownerID, findButton(t, menu, "Очистить чат"), menu)
		prompt := reply(t, ctx, stub)
		confirm := findButton(t, prompt, "Очистить")
		stub.clickCard(3, ownerID+1, confirm, prompt)
		stub.clickCard(4, ownerID, findButton(t, prompt, "Отмена"), prompt)
		if cancelled := reply(t, ctx, stub); !cancelled.Edited || cancelled.Text != menu.Text {
			t.Fatalf("cancelling cleanup returned %+v", cancelled)
		}
		stub.clickCard(5, ownerID, confirm, menu)
		waitFor(t, ctx, func() bool { return stub.offset.Load() == 6 })
		if len(stub.deleteCalls) != 0 {
			t.Fatal("cleanup ran without a confirmation from the owner on the confirmation card")
		}

		want = append(want, prompt.MessageID)
		stub.command(6, ownerID, "/clear")
		prompt = reply(t, ctx, stub)
		sendChatAlert(t, ctx, bot, stub, "Новый алерт")
		stub.clickCard(7, ownerID, findButton(t, prompt, "Очистить"), prompt)
		if cleaned := reply(t, ctx, stub); !cleaned.Edited || cleaned.MessageID != prompt.MessageID ||
			!strings.Contains(cleaned.Text, "Очистка чата завершена.") {
			t.Fatalf("cleanup returned %+v", cleaned)
		}
		first, second := readChatDelete(t, ctx, stub), readChatDelete(t, ctx, stub)
		if len(first) != 100 || !slices.Equal(append(first, second...), want) {
			t.Fatalf("deleted IDs = %v + %v, want %v", first, second, want)
		}
		sendChatAlert(t, ctx, bot, stub, "Алерт после очистки")
	})
	t.Run("empty_history", func(t *testing.T) {
		bot, stub := telegramCommands(t)
		stub.nextMessageID.Store(1000)
		dsn := notificationTestDatabase(t, t.Context())
		ctx := runCommands(t, newCleanupCommands(t, bot, dsn))
		stub.command(1, ownerID, "/clear")
		prompt := reply(t, ctx, stub)
		stub.clickCard(2, ownerID, findButton(t, prompt, "Очистить"), prompt)
		if cleaned := reply(t, ctx, stub); !strings.Contains(cleaned.Text, "Нет сообщений, которые бот может удалить.") || len(stub.deleteCalls) != 0 {
			t.Fatalf("cleanup of empty history returned %+v", cleaned)
		}
	})
	t.Run("upstream_error", func(t *testing.T) {
		bot, stub := telegramCommands(t)
		stub.nextMessageID.Store(1000)
		dsn := notificationTestDatabase(t, t.Context())
		ctx := runCommands(t, newCleanupCommands(t, bot, dsn))
		alert := sendChatAlert(t, ctx, bot, stub, "Алерт для удаления")
		stub.deleteError.Store(true)
		stub.command(1, ownerID, "/clear")
		prompt := reply(t, ctx, stub)
		stub.clickCard(2, ownerID, findButton(t, prompt, "Очистить"), prompt)
		if failed := reply(t, ctx, stub); !strings.Contains(failed.Text, "Очистка чата не завершилась.") {
			t.Fatalf("cleanup failure returned %+v", failed)
		}
		if ids := readChatDelete(t, ctx, stub); !slices.Equal(ids, []int64{alert.MessageID}) {
			t.Fatalf("cleanup tried to delete %v, want %d", ids, alert.MessageID)
		}
		stub.command(3, ownerID, "/clear")
		retry := reply(t, ctx, stub)
		stub.clickCard(4, ownerID, findButton(t, retry, "Очистить"), retry)
		if cleaned := reply(t, ctx, stub); !strings.Contains(cleaned.Text, "Очистка чата завершена.") {
			t.Fatalf("cleanup retry returned %+v", cleaned)
		}
		if ids := readChatDelete(t, ctx, stub); !slices.Equal(ids, []int64{alert.MessageID, prompt.MessageID}) {
			t.Fatalf("cleanup retry tried to delete %v, want %d and %d", ids, alert.MessageID, prompt.MessageID)
		}
	})
}

func newCleanupCommands(t *testing.T, bot *notifications.Telegram, dsn string) *notifications.PortfolioCommands {
	t.Helper()
	receipts := openTestDeliveryReceipts(t, t.Context(), dsn, bot)
	commands, err := notifications.NewPortfolioCommands(bot, "", fmt.Sprint(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	if err := commands.ConfigureChatCleanup(receipts); err != nil {
		t.Fatal(err)
	}
	return commands
}

func sendChatAlert(t *testing.T, ctx context.Context, bot *notifications.Telegram, stub *telegramStub, message string) telegramMessage {
	t.Helper()
	if err := bot.Send(ctx, message); err != nil {
		t.Fatal(err)
	}
	card := reply(t, ctx, stub)
	if card.Text != message {
		t.Fatalf("sent %q, got %q", message, card.Text)
	}
	return card
}

func readChatDelete(t *testing.T, ctx context.Context, stub *telegramStub) []int64 {
	t.Helper()
	select {
	case ids := <-stub.deleteCalls:
		return ids
	case <-ctx.Done():
		t.Fatalf("Telegram deletion request not received: %v", ctx.Err())
		return nil
	}
}
