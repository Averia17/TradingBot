package tests

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/notifications/internal/fill_event"
	"tradingbot/notifications/internal/notifications"
)

const (
	fakeToken = "123456:fake_token"
	chatID    = 4294967297
	ownerID   = 9
)

type telegramButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
	URL  string `json:"url"`
}

type telegramMessage struct {
	ChatID    int64  `json:"chat_id"`
	MessageID int64  `json:"message_id"`
	Text      string `json:"text"`
	Edited    bool   `json:"-"`
	Keyboard  struct {
		Rows       [][]telegramButton `json:"inline_keyboard"`
		ForceReply bool               `json:"force_reply"`
	} `json:"reply_markup"`
	Preview struct {
		Disabled bool `json:"is_disabled"`
	} `json:"link_preview_options"`
}

type telegramPhoto struct {
	Filename string
	Caption  string
	Data     []byte
	Reply    string
}

type telegramStub struct {
	updates       chan json.RawMessage
	replies       chan telegramMessage
	photos        chan telegramPhoto
	menus         chan []string
	menuSet       atomic.Bool
	offset        atomic.Int64
	clicks        atomic.Int64
	editError     atomic.Pointer[string]
	nextMessageID atomic.Int64
	messageDate   atomic.Int64
	deleteCalls   chan []int64
	deleteError   atomic.Bool
}

func testTelegram(t *testing.T, handler http.HandlerFunc) *notifications.Telegram {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	origin, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	old := http.DefaultTransport
	http.DefaultTransport = telegramTransport{old, origin}
	t.Cleanup(func() { http.DefaultTransport = old })
	telegram, err := notifications.NewTelegram(fakeToken, fmt.Sprint(chatID))
	if err != nil {
		t.Fatal(err)
	}
	return telegram
}

// Only Telegram is redirected to its local HTTP stub. All requests still run
// through the production Bot API client and a real net/http transport.
type telegramTransport struct {
	next   http.RoundTripper
	origin *url.URL
}

func (transport telegramTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == "api.telegram.org" {
		req = req.Clone(req.Context())
		req.URL.Scheme = transport.origin.Scheme
		req.URL.Host = transport.origin.Host
		req.Host = transport.origin.Host
	}
	return transport.next.RoundTrip(req)
}

func telegramCommands(t *testing.T) (*notifications.Telegram, *telegramStub) {
	t.Helper()
	stub := &telegramStub{
		updates: make(chan json.RawMessage, 16), replies: make(chan telegramMessage, 16), menus: make(chan []string, 1),
		photos: make(chan telegramPhoto, 4), deleteCalls: make(chan []int64, 4),
	}
	bot := testTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		method, valid := strings.CutPrefix(r.URL.Path, "/bot"+fakeToken+"/")
		if !valid || r.Method != http.MethodPost || method != "sendPhoto" && r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected Telegram request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch method {
		case "setMyCommands":
			var body struct {
				Scope struct {
					Type   string `json:"type"`
					ChatID int64  `json:"chat_id"`
				}
				Commands []struct{ Command, Description string }
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Scope.Type != "chat" || body.Scope.ChatID != chatID {
				t.Errorf("invalid Telegram command menu scope: %+v (%v)", body.Scope, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var commands []string
			for _, entry := range body.Commands {
				if entry.Description == "" {
					t.Errorf("Telegram menu command %q has no description", entry.Command)
				}
				commands = append(commands, entry.Command)
			}
			select {
			case stub.menus <- commands:
			default:
				t.Error("Telegram command list registered twice")
			}
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "setChatMenuButton":
			var body struct {
				ChatID int64                 `json:"chat_id"`
				Button struct{ Type string } `json:"menu_button"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ChatID != chatID || body.Button.Type != "commands" {
				t.Errorf("invalid Telegram menu button: %+v (%v)", body, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			stub.menuSet.Store(true)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "getUpdates":
			var body struct{ Offset int64 }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			stub.offset.Store(body.Offset)
			// Block until an update, as Telegram long polling does.
			select {
			case update := <-stub.updates:
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": []json.RawMessage{update}})
			case <-r.Context().Done():
			}
		case "answerCallbackQuery":
			stub.clicks.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "deleteMessages":
			var body struct {
				ChatID int64   `json:"chat_id"`
				IDs    []int64 `json:"message_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ChatID != chatID || len(body.IDs) < 1 || len(body.IDs) > 100 {
				t.Errorf("invalid Telegram delete request: %+v (%v)", body, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			select {
			case stub.deleteCalls <- body.IDs:
			case <-r.Context().Done():
				return
			}
			if stub.deleteError.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"ok":true,"result":true}`)
		case "sendPhoto":
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			file, header, err := r.FormFile("photo")
			if err != nil {
				t.Errorf("invalid Telegram photo form: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			defer file.Close()
			data, err := io.ReadAll(file)
			if err != nil || r.FormValue("chat_id") != fmt.Sprint(chatID) {
				t.Errorf("invalid Telegram photo upload: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			select {
			case stub.photos <- telegramPhoto{header.Filename, r.FormValue("caption"), data, r.FormValue("reply_parameters")}:
				writeTelegramSuccess(w)
			case <-r.Context().Done():
			}
		case "sendMessage", "editMessageText":
			var body telegramMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ChatID != chatID {
				t.Errorf("invalid Telegram message: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			body.Edited = method == "editMessageText"
			if body.Edited {
				if body.MessageID != 10 && stub.nextMessageID.Load() == 0 {
					t.Errorf("editing unexpected message ID %d", body.MessageID)
				}
				if description := stub.editError.Swap(nil); description != nil {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprintf(w, `{"ok":false,"error_code":400,"description":%q}`, *description)
					return
				}
			} else if stub.nextMessageID.Load() != 0 {
				body.MessageID = stub.nextMessageID.Add(1)
			} else {
				body.MessageID = 10
			}
			date := stub.messageDate.Swap(0)
			if date == 0 {
				date = time.Now().Unix()
			}
			select {
			case stub.replies <- body:
				fmt.Fprintf(w, `{"ok":true,"result":{"message_id":%d,"date":%d,"chat":{"id":%d,"type":"private"}}}`, body.MessageID, date, chatID)
			case <-r.Context().Done():
			}
		default:
			t.Errorf("unexpected Telegram endpoint: %s", method)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	return bot, stub
}

func (s *telegramStub) command(updateID, user int64, text string) {
	s.updates <- json.RawMessage(fmt.Sprintf(`{"update_id":%d,"message":{"message_id":%d,
		"from":{"id":%d},"chat":{"id":%d,"type":"private"},"text":%q}}`, updateID, updateID, user, chatID, text))
}

func (s *telegramStub) click(updateID, user int64, data string) {
	s.clickMessage(updateID, user, data, "")
}

func (s *telegramStub) clickMessage(updateID, user int64, data, message string) {
	s.clickCard(updateID, user, data, telegramMessage{MessageID: 10, Text: message})
}

func (s *telegramStub) clickCard(updateID, user int64, data string, card telegramMessage) {
	s.updates <- json.RawMessage(fmt.Sprintf(`{"update_id":%d,"callback_query":{"id":"fixture-%d",
		"from":{"id":%d},"message":{"message_id":%d,"chat":{"id":%d,"type":"private"},"text":%q},"data":%q}}`,
		updateID, updateID, user, card.MessageID, chatID, card.Text, data))
}

func writeTelegramSuccess(w http.ResponseWriter) {
	fmt.Fprintf(w, `{"ok":true,"result":{"message_id":10,"chat":{"id":%d,"type":"private"}}}`, chatID)
}

func testServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func telegramDelivery(t *testing.T, status int, response string, text ...string) (*notifications.Telegram, *atomic.Int32) {
	t.Helper()
	var attempts atomic.Int32
	bot := testTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		attempt := attempts.Add(1)
		var message telegramMessage
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil || message.ChatID != chatID ||
			r.Method != http.MethodPost || r.URL.Path != "/bot"+fakeToken+"/sendMessage" {
			t.Errorf("unexpected Telegram delivery %+v (%v)", message, err)
		}
		for _, part := range text {
			if !strings.Contains(message.Text, part) {
				t.Errorf("Telegram delivery omitted %q: %q", part, message.Text)
			}
		}
		if response != "" && attempt == 1 {
			w.WriteHeader(status)
			fmt.Fprint(w, response)
			return
		}
		writeTelegramSuccess(w)
	})
	return bot, &attempts
}

func rehearsalTelegram(t *testing.T, expected map[string]fill_event.PaperEvent, deliveries chan<- string) *notifications.Telegram {
	t.Helper()
	return testTelegram(t, func(w http.ResponseWriter, r *http.Request) {
		var message telegramMessage
		err := json.NewDecoder(io.LimitReader(r.Body, 32<<10)).Decode(&message)
		_, id, found := strings.Cut(message.Text, "\nID исполнения: ")
		event, expectedID := expected[id]
		marker := "[PAPER · СИМУЛЯЦИЯ] Покупка "
		if event.Side == "SELL" {
			marker = "[PAPER · СИМУЛЯЦИЯ] Продажа "
		}
		if r.Method != http.MethodPost || r.URL.Path != "/bot"+fakeToken+"/sendMessage" ||
			err != nil || message.ChatID != chatID || !found || !expectedID ||
			!strings.HasPrefix(message.Text, marker+event.InstrumentID+"\n") ||
			!strings.Contains(message.Text, "\nВаловая сумма: "+event.GrossUSD+" USD\n") {
			t.Error("Telegram request differs from the committed paper fill")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case deliveries <- id:
			writeTelegramSuccess(w)
		default:
			t.Error("too many Telegram delivery attempts")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
}
