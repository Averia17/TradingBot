package tests

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestScheduledResearchNotificationAckRetry(t *testing.T) {
	const path = "/v1/research/portfolio-refresh/notifications"
	const jobID = "9a7e35e4-7fae-40be-9d96-c586cb95bad2"
	token := strings.Repeat("a", 64)
	var acknowledged, startAckAttempts atomic.Int32
	research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing research notification authorization")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + path:
			switch acknowledged.Load() {
			case 0:
				fmt.Fprintf(w, `{"schema_version":"1.0","event_id":1,"status":"leased","job_id":%q}`, jobID)
			case 1:
				fmt.Fprintf(w, `{"schema_version":"1.0","event_id":2,"status":"failed","job_id":%q}`, jobID)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		case "POST " + path + "/1/ack":
			if startAckAttempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			acknowledged.Store(1)
			w.WriteHeader(http.StatusNoContent)
		case "POST " + path + "/2/ack":
			acknowledged.Store(2)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected research request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	bot, stub := telegramCommands(t)
	ctx := startCommands(t, bot, "", research.URL, token)
	if message := reply(t, ctx, stub).Text; !strings.Contains(message, "Начался новый анализ") {
		t.Fatalf("unexpected start notification: %q", message)
	}
	if message := reply(t, ctx, stub).Text; !strings.Contains(message, "завершился ошибкой") {
		t.Fatalf("unexpected terminal notification after acknowledgment retry: %q", message)
	}
	waitFor(t, ctx, func() bool { return acknowledged.Load() == 2 })
	if attempts := startAckAttempts.Load(); attempts != 2 {
		t.Fatalf("start acknowledgments = %d, want 2", attempts)
	}
}
