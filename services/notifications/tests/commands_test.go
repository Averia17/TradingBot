package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"tradingbot/notifications/internal/notifications"
)

func TestHelpCommand(t *testing.T) {
	t.Run("all_features", func(t *testing.T) {
		backend := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet && r.URL.Path == "/v1/research/portfolio-refresh/notifications" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			t.Errorf("help called an unexpected backend endpoint: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		})
		bot, stub := telegramCommands(t)
		commands, err := notifications.NewPortfolioCommands(bot, backend.URL, fmt.Sprint(ownerID))
		if err != nil {
			t.Fatal(err)
		}
		for _, err := range []error{
			commands.ConfigureResearch(backend.URL),
			commands.ConfigureResearchRefresh(strings.Repeat("a", 64), nil),
			commands.ConfigureHealth(fmt.Sprintf(`[{"name":"Trading API","url":%q}]`, backend.URL), nil, nil),
			commands.ConfigurePhantomReview("https://trade.example.net/review"),
		} {
			if err != nil {
				t.Fatal(err)
			}
		}
		ctx := runCommands(t, commands)
		waitFor(t, ctx, stub.menuSet.Load)
		if got, want := <-stub.menus, []string{"research_report", "health", "portfolio", "papers", "trade", "help"}; !slices.Equal(got, want) {
			t.Fatalf("Telegram menu = %v, want %v", got, want)
		}
		stub.command(1, ownerID+1, "/help")
		waitFor(t, ctx, func() bool { return stub.offset.Load() == 2 })
		if len(stub.replies) != 0 {
			t.Fatal("unauthorized user received help")
		}
		stub.command(2, ownerID, "/help")
		help := reply(t, ctx, stub)
		for _, label := range []string{"Последний отчёт", "Список наблюдения", "Состояние системы", "PAPER-портфель",
			"Торговля Jupiter", "Запустить анализ TradingAgents"} {
			findButton(t, help, label)
		}
		if strings.Contains(help.Text, "/papers add") {
			t.Fatalf("unexpected command reference in menu: %q", help.Text)
		}
		stub.click(3, ownerID, findButton(t, help, "Ручные команды"))
		reference := reply(t, ctx, stub)
		if !reference.Edited {
			t.Fatal("opening the command reference sent a new message")
		}
		for _, command := range []string{
			"/help", "/start", "/portfolio", "/portfolio positions", "/portfolio performance [7d|30d|all]",
			"/research", "/research report", "/research_report ТИКЕР", "/papers", "/papers available [префикс]", "/papers add ТИКЕР",
			"/papers remove ТИКЕР", "/health", "/trade", "/positions", "/performance", "/paper_add", "/paper_remove", "/healthcheck",
		} {
			if !strings.Contains(reference.Text, command) {
				t.Errorf("help omitted %q: %q", command, reference.Text)
			}
		}
		stub.command(4, ownerID, "/start")
		if got := reply(t, ctx, stub); got.Text != help.Text {
			t.Fatalf("/start returned %q, want the same text as /help", got.Text)
		}
	})
	t.Run("help_only", func(t *testing.T) {
		bot, stub := telegramCommands(t)
		ctx := startCommands(t, bot, "", "", "")
		waitFor(t, ctx, stub.menuSet.Load)
		if got := <-stub.menus; !slices.Equal(got, []string{"help"}) {
			t.Fatalf("Telegram menu in help-only configuration = %v", got)
		}
		stub.command(1, ownerID, "/help")
		help := reply(t, ctx, stub)
		if !strings.Contains(help.Text, "/help") || len(help.Keyboard.Rows) != 0 {
			t.Fatalf("unexpected help response: %+v", help)
		}
		for _, command := range []string{"/portfolio", "/research", "/papers", "/health", "/trade"} {
			if strings.Contains(help.Text, command) {
				t.Errorf("help advertised disabled command %s", command)
			}
		}
	})
}

func TestPortfolioSubcommands(t *testing.T) {
	payload := fixture(t, "valid-paper-portfolio-report")
	periods := []string{"30d", "7d", "7d", "30d", "all"}
	var requests atomic.Int32
	analytics := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		period := r.URL.Query().Get("period")
		index := int(requests.Add(1)) - 1
		if r.Method != http.MethodGet || r.URL.Path != "/v1/portfolio" || index >= len(periods) || period != periods[index] {
			t.Errorf("unexpected analytics request %s %s", r.Method, r.URL)
		}
		fmt.Fprint(w, strings.Replace(string(payload), `"7d"`, fmt.Sprintf("%q", period), 1))
	})
	bot, stub := telegramCommands(t)
	ctx := startCommands(t, bot, analytics.URL, "", "")
	var periodsCard telegramMessage
	for i, step := range []struct{ command, expected string }{
		{"/portfolio positions", "equity:ABC"},
		{"/portfolio performance 7d", "1.25%"},
		{"/performance 7d", "1.25%"},
		{"/positions", "equity:ABC"},
		{"/portfolio performance 1d", "/portfolio performance [7d|30d|all]"},
	} {
		stub.command(int64(i+1), ownerID, step.command)
		message := reply(t, ctx, stub)
		if !strings.Contains(message.Text, step.expected) {
			t.Fatalf("%s: %q, want %q", step.command, message.Text, step.expected)
		}
		if step.command == "/performance 7d" {
			periodsCard = message
		}
	}
	stub.click(6, ownerID, findButton(t, periodsCard, "Всё время"))
	all := reply(t, ctx, stub)
	if !all.Edited || findButton(t, all, "✓ Всё время") != "period:all" {
		t.Fatalf("period selection did not update the current card: %+v", all)
	}
	stub.click(7, ownerID, findButton(t, all, "Детали расчёта"))
	if details := reply(t, ctx, stub); !details.Edited ||
		!strings.Contains(details.Text, "Запрошенный период: all") {
		t.Fatalf("calculation details used a different period: %+v", details)
	}
	if got := int(requests.Load()); got != len(periods) {
		t.Fatalf("analytics requests = %d, want %d", got, len(periods))
	}
}

func TestScreenNavigationWithStaleTelegramMessage(t *testing.T) {
	bot, stub := telegramCommands(t)
	ctx := startCommands(t, bot, "", "", "")
	unchanged := "Bad Request: message is not modified"
	stub.editError.Store(&unchanged)
	stub.click(1, ownerID, "menu:commands")
	waitFor(t, ctx, func() bool { return stub.offset.Load() == 2 })
	if len(stub.replies) != 0 {
		t.Fatal("an unchanged screen produced a duplicate message")
	}
	deleted := "Bad Request: message to edit not found"
	stub.editError.Store(&deleted)
	stub.click(2, ownerID, "menu:commands")
	if got := reply(t, ctx, stub); got.Edited || !strings.Contains(got.Text, "Команды TradingBot") {
		t.Fatalf("a deleted card did not reopen: %+v", got)
	}
}

func TestPortfolioCommand(t *testing.T) {
	payload := strings.Replace(string(fixture(t, "valid-paper-portfolio-report")), `"7d"`, `"30d"`, 1)
	for _, tc := range []struct {
		name, body, button, text string
	}{
		{"summary_success", payload, "", "1013.5 USD"},
		{"positions_success", payload, "Позиции", "equity:ABC"},
		{"performance_success", payload, "Доходность", "1.25%"},
		{"account_details", payload, "Детали счёта", "Реализованный P&L счёта"},
		{"invalid_amount", strings.Replace(payload, `"1013.5"`, `"1e3"`, 1), "", "Отчёт PAPER сейчас недоступен."},
		{"invalid_schema", strings.Replace(payload, `"1.0"`, `"2.0"`, 1), "", "Отчёт PAPER сейчас недоступен."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests atomic.Int32
			analytics := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/portfolio" || r.URL.Query().Get("period") != "30d" {
					t.Errorf("unexpected analytics request %s %s", r.Method, r.URL)
				}
				requests.Add(1)
				fmt.Fprint(w, tc.body)
			})
			bot, stub := telegramCommands(t)
			ctx := startCommands(t, bot, analytics.URL, analytics.URL, "")
			stub.command(1, ownerID, "/portfolio")
			got := reply(t, ctx, stub)
			if tc.button != "" {
				stub.click(2, ownerID, findButton(t, got, tc.button))
				got = reply(t, ctx, stub)
				if !got.Edited {
					t.Fatal("opening portfolio details sent a new message")
				}
			}
			if !strings.Contains(got.Text, tc.text) || requests.Load() != 1 || len(stub.replies) != 0 {
				t.Fatalf("unexpected Telegram response %q, analytics requests=%d", got.Text, requests.Load())
			}
		})
	}
}

func TestPortfolioUnauthorizedUser(t *testing.T) {
	analytics := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unauthorized command reached analytics")
		w.WriteHeader(http.StatusBadRequest)
	})
	bot, stub := telegramCommands(t)
	ctx := startCommands(t, bot, analytics.URL, "", "")
	stub.command(1, ownerID+1, "/portfolio")
	waitFor(t, ctx, func() bool { return stub.offset.Load() == 2 })
	if len(stub.replies) != 0 {
		t.Fatal("unauthorized command received a portfolio reply")
	}
}

func TestResearchArchive(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		var reads atomic.Int32
		research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet || r.URL.Path != "/v1/research/portfolio-report" ||
				r.URL.RawQuery != "" || r.Header.Get("Accept") != "application/json" {
				t.Errorf("unexpected research request %s %s", r.Method, r.URL)
			}
			reads.Add(1)
			fmt.Fprintf(w, `{"schema_version":"1.0","status":"ready","report_id":%q,"as_of":"2026-10-19T20:00:00Z",
				"sections":[{"title":"Краткий анализ","text":"AAPL · HOLD\nОтскок пока не подтверждён."},
				{"title":"Портфель","text":"Анализ позиций"},
				{"title":"AAPL","text":"Инструментальный тезис"}]}`, strings.Repeat("a", 64))
		})
		bot, stub := telegramCommands(t)
		ctx := startCommands(t, bot, "", research.URL, "")
		stub.command(1, ownerID, "/start")
		start := reply(t, ctx, stub)
		button := findButton(t, start, "Последний отчёт")
		stub.click(2, ownerID+1, button)
		stub.click(3, ownerID, button)
		first := reply(t, ctx, stub)
		if !first.Preview.Disabled || !strings.Contains(first.Text, "Отскок пока не подтверждён") ||
			strings.Contains(first.Text, "Анализ позиций") {
			t.Fatalf("invalid first page: %q", first.Text)
		}
		stub.click(4, ownerID, findButton(t, first, "Полный отчёт"))
		second := reply(t, ctx, stub)
		if !strings.Contains(second.Text, "Анализ позиций") || reads.Load() != 1 || stub.clicks.Load() != 2 {
			t.Fatalf("invalid paged archive response: %q, reads=%d, callbacks=%d", second.Text, reads.Load(), stub.clicks.Load())
		}
		stub.click(5, ownerID, findButton(t, second, "Следующая →"))
		if details := reply(t, ctx, stub); !strings.Contains(details.Text, "Инструментальный тезис") {
			t.Fatalf("missing full report details: %q", details.Text)
		}
	})
	for _, tc := range []struct{ name, body, text string }{
		{"empty_archive", `{"schema_version":"1.0","status":"not_available"}`, "Сохранённых отчётов"},
		{"invalid_archive", `{"schema_version":"1.0","status":"ready","sections":[]}`, "Отчёт TradingAgents сейчас недоступен."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			research := testServer(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, tc.body) })
			bot, stub := telegramCommands(t)
			ctx := startCommands(t, bot, "", research.URL, "")
			stub.command(1, ownerID, "/research")
			if message := reply(t, ctx, stub); !strings.Contains(message.Text, tc.text) {
				t.Fatalf("unexpected reply: %q", message.Text)
			}
		})
	}
}

func TestResearchRefreshSuccess(t *testing.T) {
	dsn := researchNotificationTestDatabase(t)
	const jobID = "9a7e35e4-7fae-40be-9d96-c586cb95bad2"
	token := strings.Repeat("a", 64)
	var starts, reads, acked atomic.Int32
	var deliver atomic.Bool
	research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/research/portfolio-report" {
			fmt.Fprint(w, `{"schema_version":"1.0","status":"not_available"}`)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing refresh authorization")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/research/portfolio-refresh/notifications":
			if !deliver.Load() || acked.Load() == 2 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			status := "leased"
			if acked.Load() == 1 {
				status = "completed"
			}
			fmt.Fprintf(w, `{"schema_version":"1.0","event_id":%d,"status":%q,"job_id":%q}`, acked.Load()+1, status, jobID)
		case "POST /v1/research/portfolio-refresh/notifications/1/ack",
			"POST /v1/research/portfolio-refresh/notifications/2/ack":
			acked.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case "POST /v1/research/portfolio-refresh":
			starts.Add(1)
			var body struct {
				RequestID string `json:"request_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.RequestID) != 36 {
				t.Errorf("invalid refresh request: %v", err)
			}
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprintf(w, `{"schema_version":"1.0","status":"queued","job_id":%q}`, jobID)
		case "GET /v1/research/portfolio-refresh/" + jobID:
			reads.Add(1)
			fmt.Fprintf(w, `{"schema_version":"1.0","status":"completed","job_id":%q,
				"report":{"schema_version":"1.0","status":"ready","report_id":%q,"as_of":"2026-10-19T20:00:00Z",
				"sections":[{"title":"Краткий анализ","text":"AMZN · BUY\nЦена закрепилась выше уровня входа."},
				{"title":"Портфель","text":"Анализ завершённого задания"}]}}`, jobID, strings.Repeat("a", 64))
		default:
			t.Errorf("unexpected research request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	bot, stub := telegramCommands(t)
	receipts := openTestDeliveryReceipts(t, t.Context(), dsn, bot)
	ctx := startCommandsWithReceipts(t, bot, "", research.URL, token, receipts)
	stub.command(1, ownerID, "/research_report")
	if got := reply(t, ctx, stub).Text; !strings.Contains(got, "Сохранённых отчётов") || starts.Load() != 0 {
		t.Fatalf("archive lookup returned %q, jobs started=%d", got, starts.Load())
	}
	stub.command(2, ownerID, "/start")
	button := findButton(t, reply(t, ctx, stub), "Запустить анализ TradingAgents")
	stub.click(3, ownerID, button)
	if message := reply(t, ctx, stub); !strings.Contains(message.Text, "в очереди") {
		t.Fatalf("unexpected queued reply: %q", message.Text)
	}
	deliver.Store(true)
	if message := reply(t, ctx, stub); !strings.Contains(message.Text, "Начался новый анализ") {
		t.Fatalf("unexpected start notification: %q", message.Text)
	}
	summary := reply(t, ctx, stub)
	if !strings.Contains(summary.Text, "Анализ TradingAgents завершён") ||
		!strings.Contains(summary.Text, "Цена закрепилась выше уровня входа") || starts.Load() != 1 || reads.Load() != 1 {
		t.Fatalf("unexpected completion: %q, starts=%d, reads=%d", summary.Text, starts.Load(), reads.Load())
	}
	stub.click(4, ownerID, findButton(t, summary, "Полный отчёт"))
	if details := reply(t, ctx, stub); !strings.Contains(details.Text, "Анализ завершённого задания") {
		t.Fatalf("missing full completion report: %q", details.Text)
	}
	waitFor(t, ctx, func() bool { return acked.Load() == 2 })
}

func TestResearchRefreshRefusal(t *testing.T) {
	const jobID = "9a7e35e4-7fae-40be-9d96-c586cb95bad2"
	for _, tc := range []struct {
		name, body, text string
		status           int
	}{
		{"empty_inputs", `{"error":"research_input_unavailable","category":"dependency","detail":"PRIVATE EXTERNAL TEXT"}`,
			"Проверьте счёт PAPER и обновление архива рыночных данных.", http.StatusServiceUnavailable},
		{"no_targets", `{"error":"research_input_unavailable","reason":"research_no_targets"}`,
			"Для анализа нужна хотя бы одна бумага", http.StatusUnprocessableEntity},
		{"market_archive", `{"error":"research_input_unavailable","reason":"research_market_unavailable"}`,
			"Для выбранных бумаг нет актуальных данных в архиве.", http.StatusServiceUnavailable},
		{"expired_job", fmt.Sprintf(`{"schema_version":"1.0","status":"expired","job_id":%q,"stop_reason":"research_snapshot_expired"}`, jobID),
			"Истёк срок актуальности снимка портфеля", http.StatusOK},
		{"failed_job", fmt.Sprintf(`{"schema_version":"1.0","status":"failed","job_id":%q}`, jobID),
			"Причина в записи задания отсутствует.", http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/research/portfolio-refresh/notifications" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Method != http.MethodPost || r.URL.Path != "/v1/research/portfolio-refresh" {
					t.Errorf("unexpected refresh request %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			})
			bot, stub := telegramCommands(t)
			ctx := startCommands(t, bot, "", research.URL, strings.Repeat("a", 64))
			stub.command(1, ownerID, "/research")
			card := reply(t, ctx, stub)
			if !strings.Contains(card.Text, tc.text) || strings.Contains(card.Text, "PRIVATE EXTERNAL TEXT") {
				t.Fatalf("unexpected Telegram response %q", card.Text)
			}
			if tc.name == "no_targets" {
				findButton(t, card, "Добавить бумагу")
			}
		})
	}
}

func findButton(t *testing.T, message telegramMessage, label string) string {
	t.Helper()
	for _, row := range message.Keyboard.Rows {
		for _, button := range row {
			if button.Text == label && button.Data != "" && len(button.Data) <= 64 {
				return button.Data
			}
		}
	}
	t.Fatalf("Telegram response omitted button %q: %+v", label, message)
	return ""
}
