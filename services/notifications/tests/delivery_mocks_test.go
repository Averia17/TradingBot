package tests

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"tradingbot/notifications/internal/notifications"
)

func blockedTelegramDelivery(t *testing.T) (*notifications.Telegram, <-chan struct{}, chan struct{}, *atomic.Int32) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	bot := testTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			close(entered)
		}
		select {
		case <-release:
			fmt.Fprintf(w, `{"ok":true,"result":{"message_id":1,"chat":{"id":%d,"type":"private"}}}`, chatID)
		case <-r.Context().Done():
		}
	})
	return bot, entered, release, &attempts
}
