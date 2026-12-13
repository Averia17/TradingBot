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
	stub.click(3, ownerID, findButton(t, reply(t, ctx, stub), "Список наблюдения"))
	list := reply(t, ctx, stub)
	if !list.Edited || !strings.Contains(list.Text, "NVDA") || strings.Contains(list.Text, "/papers add") {
		t.Fatalf("invalid list: %+v", list)
	}
	stub.command(4, ownerID, "/papers available aa")
	picker := reply(t, ctx, stub)
	stub.click(5, ownerID, findButton(t, picker, "Найти по тикеру"))
	prompt := reply(t, ctx, stub)
	if prompt.Edited || !prompt.Keyboard.ForceReply {
		t.Fatalf("search did not prompt for a Telegram reply: %+v", prompt)
	}
	stub.updates <- json.RawMessage(fmt.Sprintf(`{"update_id":6,"message":{"message_id":50,
		"from":{"id":%d},"chat":{"id":%d,"type":"private"},"text":"aa",
		"reply_to_message":{"from":{"id":123456,"is_bot":true},"text":%q}}}`, ownerID, chatID, prompt.Text))
	stub.click(7, ownerID, findButton(t, reply(t, ctx, stub), "AAPL"))
	confirmation := reply(t, ctx, stub)
	if !confirmation.Edited || !strings.Contains(confirmation.Text, "Добавить AAPL в список") || mutations.Load() != 0 {
		t.Fatalf("picking a ticker should ask for confirmation: %+v", confirmation)
	}
	stub.click(8, ownerID+1, findButton(t, confirmation, "Добавить AAPL"))
	stub.click(9, ownerID, findButton(t, confirmation, "Добавить AAPL"))
	list = reply(t, ctx, stub)
	if !list.Edited || !strings.Contains(list.Text, "AAPL добавлена") || mutations.Load() != 1 {
		t.Fatalf("unexpected result after confirmation: %+v", list)
	}
	stub.click(10, ownerID, findButton(t, list, "Убрать из списка"))
	stub.click(11, ownerID, findButton(t, reply(t, ctx, stub), "NVDA"))
	stub.click(12, ownerID, findButton(t, reply(t, ctx, stub), "Отмена"))
	if picker := reply(t, ctx, stub); !picker.Edited || mutations.Load() != 1 {
		t.Fatalf("cancelling removal mutated the list: %+v", picker)
	}
	for i, step := range []struct{ command, expected string }{
		{"/papers remove NVDA", "NVDA убрана"},
		{"/paper_add FAKE", "нет однозначной записи"},
		{"/paper_remove", "/papers remove ТИКЕР"},
		{"/papers add AAPL NVDA", "/papers add ТИКЕР"},
	} {
		stub.command(int64(13+i), ownerID, step.command)
		if got := reply(t, ctx, stub).Text; !strings.Contains(got, step.expected) {
			t.Fatalf("%s: %q, want %q", step.command, got, step.expected)
		}
	}
	if mutations.Load() != 3 {
		t.Fatalf("mutations = %d, want 3", mutations.Load())
	}
}
