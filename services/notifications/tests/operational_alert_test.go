package tests

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/twmb/franz-go/pkg/kgo"

	"tradingbot/notifications/internal/notifications"
)

func TestJupiterResearchBriefOpensPaperAndChart(t *testing.T) {
	brokers, client := connectKafka(t, t.Context(), false)
	const topic = "tradingbot.operations.alert.v1"
	const jobID = "9a7e35e4-7fae-40be-9d96-c586cb95bad2"
	group := "research-brief-" + strings.ToLower(rand.Text())
	startOffset(t, t.Context(), client, topic, group)

	report := strings.Replace(string(fixture(t, "valid-research-portfolio-report")), `"text": "Рыночные данные NVDA"`,
		`"text": "Рыночные данные NVDA", "price_chart":{"completed_at":"2026-10-19T20:13:46Z","closes":[["2026-10-16","201.10000000"],["2026-10-19","205.30000000"]]}`, 1)
	token := strings.Repeat("a", 64)
	research := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/research/jupiter-reports/"+jobID ||
			r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-TradingBot-Research-Charts") != "1" ||
			r.Header.Get("X-TradingBot-Research-Views") != "1" || r.Header.Get("X-TradingBot-Research-Sources") != "1" {
			t.Errorf("unexpected Jupiter report request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = fmt.Fprint(w, report)
	})
	bot, stub := telegramCommands(t)
	commands, err := notifications.NewPortfolioCommands(bot, "", fmt.Sprint(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	if err := commands.ConfigureJupiterResearch(research.URL, token); err != nil {
		t.Fatal(err)
	}
	ctx := runCommands(t, commands)
	startConsumerWithDatabase(t, ctx, brokers, topic, group, bot, notificationTestDatabase(t, ctx),
		notifications.ConsumerOptions{JupiterReports: true, JupiterPrimary: true, HideJupiterBriefs: true})

	produceJupiterResearchStarted(t, client)
	started := reply(t, ctx, stub)
	if !strings.HasPrefix(started.Text, "Начался анализ TradingAgents по портфелю Jupiter.") ||
		!strings.Contains(started.Text, jobID) {
		t.Fatalf("unexpected Jupiter start notification: %q", started.Text)
	}
	key := fmt.Sprintf("%x", sha256.Sum256([]byte("jupiter-autotrade\nresearch_follow_ups\n"+jobID)))
	payload := fmt.Appendf(nil, `{"schema_version":"1","source":"jupiter-autotrade","code":"research_follow_ups","reference":%q,"detail":"Краткий анализ TradingAgents\nСтарт — 19.10 20:07:03 UTC\n🟢 AAPL · BUY\nHOLD (1) — NVDA"}`, jobID)
	record := &kgo.Record{Topic: topic, Key: []byte(key), Value: payload}
	if err := client.ProduceSync(ctx, record).FirstErr(); err != nil {
		t.Fatal(err)
	}
	brief := reply(t, ctx, stub)
	details := findButton(t, brief, "По бумаге")
	_ = findButton(t, brief, "Что изменилось")
	_ = findButton(t, brief, "Полный отчёт")
	_ = findButton(t, brief, "В меню")
	if !strings.Contains(brief.Text, "Старт — 19.10 20:07:03 UTC") || !strings.Contains(brief.Text, "🟢 AAPL · BUY") {
		t.Fatalf("unexpected Jupiter brief %q", brief.Text)
	}
	stub.click(1, ownerID, details)
	stub.click(2, ownerID, findButton(t, reply(t, ctx, stub), "NVDA"))
	paper := reply(t, ctx, stub)
	if paper.Edited || !strings.Contains(paper.Text, "Тезис по NVDA") {
		t.Fatalf("unexpected Jupiter paper %q", paper.Text)
	}
	stub.click(3, ownerID, findButton(t, paper, "Новости"))
	if news := reply(t, ctx, stub); !strings.Contains(news.Text, "Новости по NVDA") {
		t.Fatalf("unexpected Jupiter news %q", news.Text)
	}
	stub.click(4, ownerID, findButton(t, paper, "График"))
	select {
	case photo := <-stub.photos:
		if photo.Filename != "NVDA-price.png" || len(photo.Data) == 0 {
			t.Fatalf("unexpected Jupiter chart %q", photo.Filename)
		}
	case <-ctx.Done():
		t.Fatal("Jupiter chart was not uploaded")
	}
	waitForCommit(t, ctx, client, topic, group, record.Offset+1)
}

func TestOperationalAlertDelivery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		source    string
		code      string
		reference string
		reason    string
	}{
		{"execution_fee_limit", "jupiter-autotrade", "execution_fee_limit", "slot-20261206T1500Z", "Комиссия превышает лимит политики владельца."},
		{"mint_state_changed", "jupiter-autotrade", "mint_state_changed", "slot-20261206T1500Z", "состояние токена отличается от подписанного профиля."},
		{"job_budget_exhausted", "trading-api", "research_job_budget_exhausted", "job-1", "Исчерпан лимит вызовов модели для этого задания."},
		{"daily_budget_exhausted", "trading-api", "research_daily_budget_exhausted", "job-2", "Исчерпан общий лимит вызовов модели на сутки UTC."},
		{"daily_limit_missing", "trading-api", "research_daily_limit_missing", "job-3", "На сутки UTC не задан лимит вызовов модели. Вызов заблокирован."},
		{"legacy_budget_unknown", "trading-api", "research_legacy_budget_unknown", "job-4", "Не удалось подтвердить остаток вызовов для старого задания. Вызов заблокирован."},
		{"legacy_alert", "trading-api", "budget_exhausted", "job-5", "TradingBot заблокировал вызов модели. Причина в этом событии не уточнена."},
		{"provider_credentials", "research-worker", "research_attempt_failed_chatgpt_refresh_rejected", "job-6", "Выполните tradingbot provider-login"},
		{"provider_connectivity", "research-worker", "provider_network_error", "9a7e35e4-7fae-40be-9d96-c586cb95bad2", "Статус запроса у провайдера неизвестен."},
		{"model_rate_limit", "research-worker", "provider_rate_limit", "9a7e35e4-7fae-40be-9d96-c586cb95bad2:2", "Проверьте лимиты и остаток квоты в аккаунте провайдера"},
		{"first_lease_expired", "trading-api", "research_lease_expired", "9a7e35e4-7fae-40be-9d96-c586cb95bad2:1", "Срок аренды попытки истёк"},
		{"fourth_attempt", "research-worker", "provider_network_error", "9a7e35e4-7fae-40be-9d96-c586cb95bad2:4", "Статус запроса у провайдера неизвестен."},
		{"fifth_attempt", "research-worker", "provider_bad_request", "9a7e35e4-7fae-40be-9d96-c586cb95bad2:5", "Провайдер отклонил запрос к модели (HTTP 400)."},
		{"provider_schema_rejected", "research-worker", "provider_bad_request_invalid_json_schema", "9a7e35e4-7fae-40be-9d96-c586cb95bad2:1", "Провайдер отклонил JSON-схему структурированного ответа (HTTP 400)."},
		{"result_unconfirmed", "research-worker", "research_complete_unconfirmed", "job-8", "Результат мог сохраниться."},
		{"claim_unavailable", "research-worker", "claim_unavailable", "20261213T1630Z", "Проверьте Trading API и его PostgreSQL через /readyz."},
		{"paper_cash", "accounts", "paper_insufficient_cash", "job-9", "Accounts не смог зарезервировать деньги PAPER на покупку и комиссию."},
		{"short_fee_limit", "short-execution", "execution_fee_limit", "short-1", "Комиссия Hyperliquid превышает предел для шорта."},
		{"unknown_source_code_pair", "trading-api", "execution_fee_limit", "job-10", "В уведомлении нет расшифровки причины."},
		{"research_follow_ups", "jupiter-autotrade", "research_follow_ups", "job-11", "Краткий анализ TradingAgents\nNVDA · HOLD\nПоставлены задачи дополнительной проверки — NVDA"},
		{"trade_settled", "jupiter-autotrade", "trade_settled", "9a7e35e4-7fae-40be-9d96-c586cb95bad2", "Jupiter · Покупка исполнена · NVDAx\nФактическая цена ≈ 150.000000 USDC за NVDAx"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkOperationalAlertDelivery(t, tc.source, tc.code, tc.reference, tc.reason)
		})
	}
}

func TestCombinedChatSkipsJupiterHourlyNotifications(t *testing.T) {
	ctx := t.Context()
	brokers, client := connectKafka(t, ctx, false)
	group := "combined-research-" + strings.ToLower(rand.Text())
	startOffset(t, ctx, client, notifications.AlertTopic, group)
	bot, stub := telegramCommands(t)
	startConsumerWithDatabase(t, ctx, brokers, notifications.AlertTopic, group, bot, notificationTestDatabase(t, ctx),
		notifications.ConsumerOptions{HideJupiterBriefs: true})
	produceJupiterResearchStarted(t, client)
	var last *kgo.Record
	for index, detail := range []string{
		"Краткий анализ TradingAgents\nКандидаты TradingAgents при HOLD",
		"Краткий анализ\nNVDA · HOLD",
		"Повторный анализ TradingAgents · NVDA\nБыло HOLD → стало BUY",
	} {
		id := fmt.Sprintf("job-%d", index)
		key := fmt.Sprintf("%x", sha256.Sum256([]byte("jupiter-autotrade\nresearch_follow_ups\n"+id)))
		payload := fmt.Appendf(nil, `{"schema_version":"1","source":"jupiter-autotrade","code":"research_follow_ups","reference":%q,"detail":%q}`, id, detail)
		last = &kgo.Record{Topic: notifications.AlertTopic, Key: []byte(key), Value: payload}
		if err := client.ProduceSync(ctx, last).FirstErr(); err != nil {
			t.Fatal(err)
		}
	}
	if got := reply(t, ctx, stub).Text; !strings.HasPrefix(got, "Повторный анализ TradingAgents") {
		t.Fatalf("unexpected Telegram notification: %q", got)
	}
	waitForCommit(t, ctx, client, notifications.AlertTopic, group, last.Offset+1)
}

func TestJupiterPrimaryDeliversResearchStart(t *testing.T) {
	ctx := t.Context()
	brokers, client := connectKafka(t, ctx, false)
	group := "jupiter-research-start-" + strings.ToLower(rand.Text())
	startOffset(t, ctx, client, notifications.AlertTopic, group)
	bot, stub := telegramCommands(t)
	startConsumerWithDatabase(t, ctx, brokers, notifications.AlertTopic, group, bot, notificationTestDatabase(t, ctx),
		notifications.ConsumerOptions{JupiterPrimary: true, HideJupiterBriefs: true, JupiterReports: true})
	record := produceJupiterResearchStarted(t, client)
	message := reply(t, ctx, stub)
	if !strings.Contains(message.Text, "Начался анализ TradingAgents по портфелю Jupiter") ||
		!strings.Contains(message.Text, "Задание — 9a7e35e4-7fae-40be-9d96-c586cb95bad2") {
		t.Fatalf("unexpected start message: %q", message.Text)
	}
	waitForCommit(t, ctx, client, notifications.AlertTopic, group, record.Offset+1)
}

func produceJupiterResearchStarted(t *testing.T, client *kgo.Client) *kgo.Record {
	t.Helper()
	const jobID = "9a7e35e4-7fae-40be-9d96-c586cb95bad2"
	key := fmt.Sprintf("%x", sha256.Sum256([]byte("trading-api\njupiter_research_started\n"+jobID)))
	payload := fmt.Appendf(nil, `{"schema_version":"1","source":"trading-api","code":"jupiter_research_started","reference":%q}`, jobID)
	record := &kgo.Record{Topic: notifications.AlertTopic, Key: []byte(key), Value: payload}
	if err := client.ProduceSync(t.Context(), record).FirstErr(); err != nil {
		t.Fatal(err)
	}
	return record
}

func checkOperationalAlertDelivery(t *testing.T, source, code, reference, reason string) {
	t.Helper()
	ctx := t.Context()
	brokers, client := connectKafka(t, ctx, false)
	const topic = "tradingbot.operations.alert.v1"
	group := "operational-alert-" + strings.ToLower(rand.Text())
	start := startOffset(t, ctx, client, topic, group)
	id := fmt.Sprintf("%x", sha256.Sum256([]byte(source+"\n"+code+"\n"+reference)))
	event := fmt.Appendf(nil, `{"schema_version":"1","source":%q,"code":%q,"reference":%q}`, source, code, reference)
	fields := []string{source, code, reason}
	if code == "research_follow_ups" || code == "trade_settled" {
		event = fmt.Appendf(event[:len(event)-1], `,"detail":%q}`, reason)
		fields = []string{reason}
	}
	if jobID, attempt, found := strings.Cut(reference, ":"); found && (source == "research-worker" || code == "research_lease_expired") {
		fields = append(fields, "Задание — "+jobID, "Попытка — "+attempt)
	} else if code == "provider_network_error" {
		fields = append(fields, "Задание — "+reference)
	} else {
		fields = append(fields, reference)
	}
	bot, _ := telegramDelivery(t, http.StatusOK, "", fields...)
	record := &kgo.Record{Topic: topic, Key: []byte(id), Value: event}
	if err := client.ProduceSync(ctx, record).FirstErr(); err != nil || record.Offset != start {
		t.Fatalf("publish alert at offset %d: %v", start, err)
	}
	startConsumer(t, ctx, brokers, topic, group, bot)
	waitForCommit(t, ctx, client, topic, group, record.Offset+1)
}
