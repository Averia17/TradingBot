package tests

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/twmb/franz-go/pkg/kgo"
)

func TestOperationalAlertDelivery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		source    string
		code      string
		reference string
		reason    string
	}{
		{"execution_fee_limit", "jupiter-autotrade", "execution_fee_limit", "slot-20261206T1500Z", "Комиссия превышает лимит политики владельца."},
		{"job_budget_exhausted", "trading-api", "research_job_budget_exhausted", "job-1", "Исчерпан лимит вызовов модели для этого задания."},
		{"daily_budget_exhausted", "trading-api", "research_daily_budget_exhausted", "job-2", "Исчерпан общий лимит вызовов модели на сутки UTC."},
		{"daily_limit_missing", "trading-api", "research_daily_limit_missing", "job-3", "На сутки UTC не задан лимит вызовов модели. Вызов заблокирован."},
		{"legacy_budget_unknown", "trading-api", "research_legacy_budget_unknown", "job-4", "Не удалось подтвердить остаток вызовов для старого задания. Вызов заблокирован."},
		{"legacy_alert", "trading-api", "budget_exhausted", "job-5", "TradingBot заблокировал вызов модели. Причина в этом событии не уточнена."},
		{"provider_credentials", "research-worker", "research_attempt_failed_chatgpt_refresh_rejected", "job-6", "Выполните tradingbot provider-login"},
		{"provider_connectivity", "research-worker", "provider_network_error", "9a7e35e4-7fae-40be-9d96-c586cb95bad2", "Статус запроса у провайдера неизвестен."},
		{"model_rate_limit", "research-worker", "provider_rate_limit", "9a7e35e4-7fae-40be-9d96-c586cb95bad2:2", "Проверьте лимиты и остаток квоты в аккаунте провайдера"},
		{"result_unconfirmed", "research-worker", "research_complete_unconfirmed", "job-8", "Результат мог сохраниться."},
		{"claim_unavailable", "research-worker", "claim_unavailable", "20261213T1630Z", "Проверьте Trading API и его PostgreSQL через /readyz."},
		{"paper_cash", "accounts", "paper_insufficient_cash", "job-9", "Accounts не смог зарезервировать деньги PAPER на покупку и комиссию."},
		{"short_fee_limit", "short-execution", "execution_fee_limit", "short-1", "Комиссия Hyperliquid превышает предел для шорта."},
		{"unknown_source_code_pair", "trading-api", "execution_fee_limit", "job-10", "В уведомлении нет расшифровки причины."},
		{"research_follow_ups", "jupiter-autotrade", "research_follow_ups", "job-11", "Краткий анализ TradingAgents\nNVDA · HOLD\nПоставлены задачи дополнительной проверки — NVDA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkOperationalAlertDelivery(t, tc.source, tc.code, tc.reference, tc.reason)
		})
	}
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
	if code == "research_follow_ups" {
		event = fmt.Appendf(event[:len(event)-1], `,"detail":%q}`, reason)
		fields = []string{reason}
	}
	if jobID, attempt, found := strings.Cut(reference, ":"); source == "research-worker" && found {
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
