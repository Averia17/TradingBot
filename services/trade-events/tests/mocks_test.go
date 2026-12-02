package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/trade-events/internal/outbox"
)

const outboxPath = "/internal/v1/paper/outbox"

type accountEntry struct {
	AccountID      string          `json:"account_id"`
	EventID        string          `json:"event_id"`
	AccountVersion int64           `json:"account_version,omitempty"`
	Payload        json.RawMessage `json:"payload"`
}

func paperFillSource(t *testing.T, entry accountEntry) (*outbox.PaperSource, *atomic.Int32) {
	t.Helper()
	var acks atomic.Int32
	source := accountsSource(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + outboxPath + "/fills/next":
			if acks.Load() == 2 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_ = json.NewEncoder(w).Encode(entry)
		case "POST " + outboxPath + "/fills/" + entry.AccountID + "/" + entry.EventID + "/ack":
			if acks.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected Accounts request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return source, &acks
}

func paperAccountSource(t *testing.T, entry accountEntry) (*outbox.PaperSource, *atomic.Bool, *atomic.Int64) {
	t.Helper()
	var acknowledged atomic.Bool
	var headVersion atomic.Int64
	headVersion.Store(entry.AccountVersion)
	source := accountsSource(t, func(w http.ResponseWriter, r *http.Request) {
		head := map[string]any{"version": "1.0", "account_id": entry.AccountID,
			"account_version": headVersion.Load(), "observed_at": time.Now().UTC()}
		switch r.Method + " " + r.URL.Path {
		case "GET " + outboxPath + "/accounts/next":
			if acknowledged.Load() {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			_ = json.NewEncoder(w).Encode(entry)
		case "POST " + outboxPath + "/accounts/" + entry.AccountID + "/1/" + entry.EventID + "/ack":
			acknowledged.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case "GET " + outboxPath + "/heads":
			_ = json.NewEncoder(w).Encode([]any{head})
		case "GET " + outboxPath + "/heads/" + entry.AccountID:
			_ = json.NewEncoder(w).Encode(head)
		case "GET " + outboxPath + "/accounts/" + entry.AccountID:
			history := []accountEntry{}
			if r.URL.Query().Get("after") == "0" {
				history = append(history, entry)
			}
			_ = json.NewEncoder(w).Encode(history)
		default:
			t.Errorf("unexpected Accounts request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return source, &acknowledged, &headVersion
}

func accountsSource(t *testing.T, handler http.HandlerFunc) *outbox.PaperSource {
	t.Helper()
	const token = "test-account-outbox-token"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("Accounts request is missing its outbox credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)
	source, err := outbox.NewPaperSource(server.URL, token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(source.Close)
	return source
}
