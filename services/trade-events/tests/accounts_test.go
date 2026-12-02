package tests

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"tradingbot/trade-events/internal/outbox"
)

func TestPaperAccountRelay(t *testing.T) {
	s := setup(t)
	data := fixture(t, "valid-paper-account-event")
	event := decode[struct {
		AccountID string `json:"account_id"`
		EventID   string `json:"event_id"`
	}](t, data)
	entry := accountEntry{AccountID: event.AccountID, EventID: event.EventID, AccountVersion: 1, Payload: data}
	source, acknowledged, headVersion := paperAccountSource(t, entry)
	t.Run("event_and_head_success", func(t *testing.T) {
		dsn := testDatabase(t, s.ctx)
		queue := s.openQueue(t, dsn)
		consumer := s.consumeNew(t, outbox.PaperAccountTopic, outbox.PaperAccountHeadTopic)
		s.start(t, func(ctx context.Context) error { return queue.RelayPaperAccounts(ctx, s.producer, source, time.Minute) })
		seen := map[string]bool{}
		for len(seen) < 2 {
			record := s.record(t, consumer)
			if string(record.Key) != entry.AccountID {
				continue
			}
			payload := decode[map[string]any](t, record.Value)
			if payload["account_id"] != entry.AccountID || payload["account_version"] != float64(1) {
				t.Fatalf("unexpected account record: %s", record.Value)
			}
			if record.Topic == outbox.PaperAccountTopic && (payload["event_id"] != entry.EventID || payload["cash_usd"] != "1000") {
				t.Fatalf("unexpected account event: %s", record.Value)
			}
			if record.Topic == outbox.PaperAccountHeadTopic && payload["observed_at"] == nil {
				t.Fatalf("head omitted observation time: %s", record.Value)
			}
			seen[record.Topic] = true
		}
		waitFor(t, s.ctx, acknowledged.Load)
		s.waitForCompletedTask(t, dsn)
	})
	t.Run("replay_success", func(t *testing.T) {
		consumer := s.consumeNew(t, outbox.PaperAccountTopic)
		count, err := outbox.ReplayPaperAccount(s.ctx, s.producer, source, entry.AccountID)
		if err != nil || count != 1 {
			t.Fatalf("replayed %d events: %v", count, err)
		}
		record := accountRecord(t, s, consumer, entry.AccountID)
		if event := decode[map[string]any](t, record.Value); event["cash_usd"] != "1000" ||
			event["event_id"] != entry.EventID {
			t.Fatalf("replay changed event: %s", record.Value)
		}
	})
	t.Run("missing_replay_version", func(t *testing.T) {
		headVersion.Store(2)
		_, err := outbox.ReplayPaperAccount(s.ctx, s.producer, source, entry.AccountID)
		if err == nil || !strings.Contains(err.Error(), "version") {
			t.Fatalf("unexpected replay error: %v", err)
		}
	})
}

func accountRecord(t *testing.T, s relayService, consumer *kgo.Client, accountID string) *kgo.Record {
	t.Helper()
	for {
		record := s.record(t, consumer)
		if record.Topic == outbox.PaperAccountTopic && bytes.Equal(record.Key, []byte(accountID)) {
			return record
		}
	}
}
