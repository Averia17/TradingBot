package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWatchlistCommands(t *testing.T) {
	const path = "/v1/research/portfolio-watchlist"
	token := strings.Repeat("a", 64)
	var mutations atomic.Int32
	research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing watchlist authorization")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/research/portfolio-refresh/notifications":
			w.WriteHeader(http.StatusNoContent)
		case "GET " + path:
			fmt.Fprint(w, `{"schema_version":"1.0","status":"ready","revision":0,"securities":[{"symbol":"NVDA","security_id":"nvidia"}]}`)
		case "GET " + path + "/available":
			if r.URL.Query().Get("prefix") != "AA" {
				t.Error("missing catalog prefix")
			}
			fmt.Fprint(w, `{"schema_version":"1.0","status":"available","revision":0,"securities":[{"symbol":"AAPL","security_id":"apple"}]}`)
		case "POST " + path:
			var body struct {
				Version string `json:"schema_version"`
				ID      string `json:"request_id"`
				Action  string `json:"action"`
				Symbol  string `json:"symbol"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.ID) != 36 || body.Version != "1.0" {
				t.Errorf("invalid watchlist request: %+v, %v", body, err)
			}
			switch mutations.Add(1) {
			case 1:
				if body.Action != "add" || body.Symbol != "AAPL" {
					t.Errorf("invalid addition: %+v", body)
				}
				fmt.Fprint(w, `{"schema_version":"1.0","status":"added","revision":1,"securities":[{"symbol":"AAPL","security_id":"apple"},{"symbol":"NVDA","security_id":"nvidia"}]}`)
			case 2:
				if body.Action != "remove" || body.Symbol != "NVDA" {
					t.Errorf("invalid removal: %+v", body)
				}
				fmt.Fprint(w, `{"schema_version":"1.0","status":"removed","revision":2,"securities":[{"symbol":"AAPL","security_id":"apple"}]}`)
			case 3:
				w.WriteHeader(http.StatusUnprocessableEntity)
				fmt.Fprint(w, `{"error":"security_unavailable"}`)
			default:
				t.Error("unexpected watchlist mutation")
				w.WriteHeader(http.StatusBadRequest)
			}
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	bot, stub := telegramCommands(t)
	ctx := startCommands(t, bot, "", research.URL, token)
	stub.command(1, ownerID+1, "/paper_remove NVDA")
	stub.command(2, ownerID, "/start")
	stub.click(3, ownerID, findButton(t, reply(t, ctx, stub), "Список бумаг"))
	if got := reply(t, ctx, stub).Text; !strings.Contains(got, "NVDA") {
		t.Fatalf("invalid list: %q", got)
	}
	for _, step := range []struct{ command, expected string }{
		{"/papers available aa", "AAPL"},
		{"/papers add aapl", "AAPL добавлена"},
		{"/papers remove NVDA", "NVDA убрана"},
		{"/paper_add FAKE", "нет однозначной записи"},
		{"/paper_remove", "/papers remove ТИКЕР"},
		{"/papers add AAPL NVDA", "/papers add ТИКЕР"},
	} {
		stub.command(stub.offset.Load()+10, ownerID, step.command)
		if got := reply(t, ctx, stub).Text; !strings.Contains(got, step.expected) {
			t.Fatalf("%s: %q, want %q", step.command, got, step.expected)
		}
	}
	if mutations.Load() != 3 {
		t.Fatalf("mutations = %d, want 3", mutations.Load())
	}
}
