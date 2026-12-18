package tests

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"tradingbot/notifications/internal/notifications"
)

func TestJupiterPrimaryAcknowledgesPaperAndLabelsItsArchive(t *testing.T) {
	dsn := researchNotificationTestDatabase(t)
	const jobID = "9a7e35e4-7fae-40be-9d96-c586cb95bad2"
	var acknowledged atomic.Bool
	research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/research/portfolio-refresh/notifications":
			if acknowledged.Load() {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			fmt.Fprintf(w, `{"schema_version":"1.0","event_id":1,"status":"completed","job_id":%q}`, jobID)
		case "POST /v1/research/portfolio-refresh/notifications/1/ack":
			acknowledged.Store(true)
			w.WriteHeader(http.StatusNoContent)
		case "GET /v1/research/portfolio-report":
			payload := strings.Replace(string(fixture(t, "valid-research-portfolio-report")), "AAPL · BUY", "🟢 AAPL · BUY", 1)
			fmt.Fprint(w, payload)
		default:
			t.Errorf("unexpected PAPER request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	bot, stub := telegramCommands(t)
	commands, err := notifications.NewPortfolioCommands(bot, "", fmt.Sprint(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	if err := commands.ConfigureResearch(research.URL); err != nil {
		t.Fatal(err)
	}
	if err := commands.ConfigureResearchRefresh(strings.Repeat("a", 64), openTestDeliveryReceipts(t, t.Context(), dsn, bot)); err != nil {
		t.Fatal(err)
	}
	commands.UseJupiterPortfolio()
	ctx := runCommands(t, commands)
	waitFor(t, ctx, acknowledged.Load)
	stub.command(1, ownerID, "/research_report")
	message := reply(t, ctx, stub).Text
	if !strings.Contains(message, "· PAPER") || !strings.Contains(message, "AAPL · BUY") || strings.Contains(message, "🟢") {
		t.Fatalf("PAPER report could be mistaken for an actionable trade: %q", message)
	}
}

func TestScheduledResearchNotificationAckRetryAfterRestart(t *testing.T) {
	dsn := researchNotificationTestDatabase(t)
	const refreshPath = "/v1/research/portfolio-refresh"
	const path = refreshPath + "/notifications"
	const jobID = "9a7e35e4-7fae-40be-9d96-c586cb95bad2"
	const details = `{"started_at":"2026-10-19T20:01:02Z","snapshot_at":"2026-10-19T20:01:00Z",
		"market_as_of":"2026-10-19T20:00:00Z","symbols":["AAPL","NVDA"],"policy_version":"paper-v2",
		"strategy_profile":"swing_3d_early_entry_v1","max_llm_calls":1,"add_only_cash_reserve_bps":1250}`
	token := strings.Repeat("a", 64)
	var acknowledged, startAckAttempts atomic.Int32
	var statusRequested atomic.Bool
	research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("missing research notification authorization")
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + path:
			if r.Header.Get("X-TradingBot-Research-Details") != "1" || r.Header.Get("X-TradingBot-Research-Stop-Reason") != "1" {
				t.Error("missing opt-in for analysis details")
			}
			switch acknowledged.Load() {
			case 0:
				fmt.Fprintf(w, `{"schema_version":"1.0","event_id":1,"status":"leased","job_id":%q,"details":%s}`, jobID, details)
			case 1:
				if !statusRequested.Load() {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				fmt.Fprintf(w, `{"schema_version":"1.0","event_id":2,"status":"failed","job_id":%q,"stop_reason":"research_attempts_exhausted"}`, jobID)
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
		case "GET " + refreshPath + "/" + jobID:
			if r.Header.Get("X-TradingBot-Research-Details") != "1" || r.Header.Get("X-TradingBot-Research-Stop-Reason") != "1" {
				t.Error("missing opt-in for stage and analysis details")
			}
			fmt.Fprintf(w, `{"schema_version":"1.0","status":"leased","job_id":%q,"stage":"awaiting_provider","details":%s}`, jobID, details)
		default:
			t.Errorf("unexpected research request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if !t.Run("first_delivery", func(t *testing.T) {
		bot, stub := telegramCommands(t)
		receipts := openTestDeliveryReceipts(t, t.Context(), dsn, bot)
		ctx := startCommandsWithReceipts(t, bot, "", research.URL, token, receipts)
		start := reply(t, ctx, stub)
		for _, line := range []string{
			"Начался новый анализ", "Портфельный анализ PAPER", "Бумаги (2) — AAPL, NVDA", "Старт — 2026-10-19 20:01:02 UTC",
			"Снимок портфеля — 2026-10-19 20:01:00 UTC", "не старше 2026-10-19 20:00:00 UTC",
			"Профиль стратегии — swing_3d_early_entry_v1", "Версия политики — paper-v2",
			"Резерв кэша для ADD — 12.50%",
		} {
			if !strings.Contains(start.Text, line) {
				t.Fatalf("start notification %q missing %q", start.Text, line)
			}
		}
		if strings.Contains(start.Text, "Лимит вызовов модели") {
			t.Fatalf("start notification advertised a historical quota: %q", start.Text)
		}
		stub.click(1, ownerID, findButton(t, start, "Проверить статус"))
		if message := reply(t, ctx, stub); !message.Edited || !strings.Contains(message.Text, "Ожидается ответ.") ||
			!strings.Contains(message.Text, "С начала прошло") || !strings.Contains(message.Text, "Бумаги (2) — AAPL, NVDA") {
			t.Fatalf("unexpected status reply: %q", message.Text)
		}
		waitFor(t, ctx, func() bool { return startAckAttempts.Load() == 1 })
	}) {
		return
	}
	statusRequested.Store(true)
	bot, stub := telegramCommands(t)
	receipts := openTestDeliveryReceipts(t, t.Context(), dsn, bot)
	ctx := startCommandsWithReceipts(t, bot, "", research.URL, token, receipts)
	if message := reply(t, ctx, stub).Text; !strings.Contains(message, "Все попытки исчерпаны") ||
		!strings.Contains(message, jobID) || !strings.Contains(message, "уведомление об ошибке") {
		t.Fatalf("unexpected terminal notification after acknowledgment retry: %q", message)
	}
	waitFor(t, ctx, func() bool { return acknowledged.Load() == 2 })
	if attempts := startAckAttempts.Load(); attempts != 2 {
		t.Fatalf("start acknowledgments = %d, want 2", attempts)
	}
}
