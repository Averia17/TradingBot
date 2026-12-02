package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"tradingbot/trade-events/internal/fill_event"
	"tradingbot/trade-events/internal/outbox"
)

func TestPaperFillRelay(t *testing.T) {
	for _, tc := range []struct {
		name         string
		direct       bool
		publications int64
	}{
		{"queued_success", false, 1},
		{"direct_success", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := setup(t)
			entry := decode[accountEntry](t, fixture(t, "valid-paper-outbox-fill"))
			want := decode[map[string]any](t, entry.Payload)
			consumer := s.consumeNew(t, fill_event.PaperTopic)
			offset := s.end(t, fill_event.PaperTopic)
			source, acks := paperFillSource(t, entry)
			var dsn string
			if tc.direct {
				s.start(t, func(ctx context.Context) error { return outbox.RelayPaperFillsDirect(ctx, s.producer, source) })
			} else {
				dsn = testDatabase(t, s.ctx)
				queue := s.openQueue(t, dsn)
				s.start(t, func(ctx context.Context) error { return queue.RelayPaper(ctx, s.producer, source) })
			}
			for range tc.publications {
				record := s.record(t, consumer)
				got := decode[map[string]any](t, record.Value)
				if string(record.Key) != want["id"] || !reflect.DeepEqual(got, want) {
					t.Fatalf("published fill differs from Accounts: %s", record.Value)
				}
			}
			waitFor(t, s.ctx, func() bool { return acks.Load() == 2 })
			if dsn != "" {
				s.waitForCompletedTask(t, dsn)
			}
			if got := s.end(t, fill_event.PaperTopic) - offset; got != tc.publications {
				t.Fatalf("published %d events, want %d", got, tc.publications)
			}
		})
	}
}

func TestPaperFillRelayInvalidSource(t *testing.T) {
	for _, name := range []string{"redirect", "invalid_identity"} {
		t.Run(name, func(t *testing.T) {
			s := setup(t)
			entry := decode[accountEntry](t, fixture(t, "valid-paper-outbox-fill"))
			entry.EventID = "mismatched-id"
			source := accountsSource(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != outboxPath+"/fills/next" {
					t.Errorf("unexpected Accounts request %s %s", r.Method, r.URL.Path)
				}
				if name == "redirect" {
					w.Header().Set("Location", "/redirect-target")
					w.WriteHeader(http.StatusTemporaryRedirect)
					return
				}
				_ = json.NewEncoder(w).Encode(entry)
			})
			err := outbox.RelayPaperFillsDirect(s.ctx, s.producer, source)
			if err == nil || name == "redirect" && !strings.Contains(err.Error(), "HTTP 307") ||
				name == "invalid_identity" && !strings.Contains(err.Error(), "fill identity") {
				t.Fatalf("unexpected relay result: %v", err)
			}
		})
	}
}

func waitFor(t *testing.T, ctx context.Context, condition func() bool) {
	t.Helper()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for !condition() {
		select {
		case <-ctx.Done():
			t.Fatalf("condition did not become true: %v", ctx.Err())
		case <-ticker.C:
		}
	}
}
