package tests

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"tradingbot/notifications/internal/fill_event"
)

func TestKafkaNotification(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantErr  string
		attempts int32
		wrongKey bool
		replace  [2]string
	}{
		{name: "success", status: http.StatusOK, attempts: 1},
		{name: "rate_limit_retry_success", status: http.StatusTooManyRequests, body: `{"ok":false,"error_code":429,"parameters":{"retry_after":1}}`, attempts: 2},
		{name: "unconfirmed_delivery", status: http.StatusOK, body: `{"ok":true,"result":{"message_id":1,"chat":{"id":42,"type":"private"}}}`, wantErr: "configured private chat", attempts: 1},
		{name: "invalid_kafka_key", status: http.StatusOK, wantErr: "key does not match", wrongKey: true},
		{name: "invalid_amount", status: http.StatusOK, wantErr: "invalid trade event", replace: [2]string{`"139.2500"`, "139.25"}},
		{name: "removed_exchange_fixture_source", status: http.StatusOK, wantErr: "invalid trade event",
			replace: [2]string{`"mode": "paper",`, `"mode": "paper", "source": "exchange_fixture",`}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
			t.Cleanup(stop)
			brokers, client := connectKafka(t, ctx, false)
			topic := "integration.notifications." + strings.ToLower(rand.Text())
			group := "notifications-" + strings.ToLower(rand.Text())
			ensureTopic(t, ctx, client, topic)
			bot, attempts := telegramDelivery(t, tc.status, tc.body, "0.000000000000000001", "139.2500 USD")
			event := fixture(t, "valid-trade-event")
			key := "paper:example:fill-1"
			if tc.wrongKey {
				key = "invalid"
			}
			if tc.replace[0] != "" {
				event = []byte(strings.Replace(string(event), tc.replace[0], tc.replace[1], 1))
			}
			record := &kgo.Record{Topic: topic, Key: []byte(key), Value: event}
			if err := client.ProduceSync(ctx, record).FirstErr(); err != nil {
				t.Fatal(err)
			}
			done := startConsumer(t, ctx, brokers, topic, group, bot)
			if tc.wantErr == "" {
				waitForCommit(t, ctx, client, topic, group, record.Offset+1)
			} else {
				select {
				case err := <-done:
					if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
						t.Fatalf("consumer failed with %v, want %q", err, tc.wantErr)
					}
				case <-ctx.Done():
					t.Fatal("consumer did not reject invalid delivery")
				}
				if got, err := committedOffset(ctx, client, topic, group); err != nil || got >= 0 {
					t.Fatalf("expected no committed offset, got %d: %v", got, err)
				}
			}
			if got := attempts.Load(); got != tc.attempts {
				t.Fatalf("Telegram delivery attempts = %d, want %d", got, tc.attempts)
			}
		})
	}
}

func TestPaperNotificationSuccess(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(stop)
	brokers, client := connectKafka(t, ctx, false)
	topic := fill_event.PaperTopic
	group := "paper-notifications-" + strings.ToLower(rand.Text())
	start := startOffset(t, ctx, client, topic, group)
	bot, _ := telegramDelivery(t, http.StatusOK, "",
		"[PAPER · СИМУЛЯЦИЯ] Покупка equity:XNAS:NVDA", "0.000000000000000003", "0.00000001 USD")
	var entry struct{ Payload json.RawMessage }
	if err := json.Unmarshal(fixture(t, "valid-paper-outbox-fill"), &entry); err != nil {
		t.Fatal(err)
	}
	record := &kgo.Record{Topic: topic, Key: []byte("paper:11111111-1111-4111-8111-111111111111:55555555-5555-4555-8555-555555555555"), Value: entry.Payload}
	if err := client.ProduceSync(ctx, record).FirstErr(); err != nil || record.Offset != start {
		t.Fatalf("publish paper event at offset %d: %v", start, err)
	}
	startConsumer(t, ctx, brokers, topic, group, bot)
	waitForCommit(t, ctx, client, topic, group, record.Offset+1)
}
