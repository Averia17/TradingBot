package tests

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tradingbot/trade-events/internal/outbox"
)

func TestOperationalAlertOutbox(t *testing.T) {
	const payload = `{"schema_version":"1","source":"research-worker","code":"budget_exhausted","reference":"job-1"}`
	checkOperationalAlertOutbox(t, payload, "research-worker\nbudget_exhausted\njob-1")
}

func TestJupiterResearchBriefOutbox(t *testing.T) {
	const payload = `{"schema_version":"1","source":"jupiter-autotrade","code":"research_follow_ups","reference":"job-1","detail":"Краткий анализ TradingAgents\nПоставлены задачи дополнительной проверки — NVDA"}`
	checkOperationalAlertOutbox(t, payload, "jupiter-autotrade\nresearch_follow_ups\njob-1")
}

func TestJupiterSettlementNoticeOutbox(t *testing.T) {
	const payload = `{"schema_version":"1","source":"jupiter-autotrade","code":"trade_settled","reference":"job-1","detail":"Jupiter · Покупка исполнена · NVDAx"}`
	checkOperationalAlertOutbox(t, payload, "jupiter-autotrade\ntrade_settled\njob-1")
}

func checkOperationalAlertOutbox(t *testing.T, payload, hashInput string) {
	t.Helper()
	run := setup(t)
	dsn := testDatabase(t, run.ctx)
	queue := run.openQueue(t, dsn)
	token := strings.Repeat("a", 64)
	handler, err := queue.AlertHandler(token, run.producer)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	consumer := run.consumeNew(t, outbox.AlertTopic)
	run.start(t, func(ctx context.Context) error { return queue.RelayAlerts(ctx, run.producer) })
	type alertRequest struct {
		token, payload string
		status         int
		category       string
	}
	steps := []alertRequest{
		{"wrong", payload, http.StatusUnauthorized, "access"},
		{token, strings.Replace(payload, "job-1", "secret with spaces", 1), http.StatusBadRequest, "validation"},
		{token, payload, http.StatusAccepted, ""},
		{token, payload, http.StatusAccepted, ""},
	}
	if strings.Contains(payload, `"detail"`) {
		steps = append(steps, alertRequest{token, strings.Replace(payload, "NVDA", "AAPL", 1), http.StatusConflict, "conflict"})
	}
	for _, step := range steps {
		req, err := http.NewRequestWithContext(run.ctx, http.MethodPost, server.URL+"/v1/operations/alerts", strings.NewReader(step.payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+step.token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if step.category != "" {
			var problem struct{ Category, Detail, Action string }
			err := json.NewDecoder(resp.Body).Decode(&problem)
			resp.Body.Close()
			if err != nil || problem.Category != step.category || problem.Action == "" ||
				strings.Contains(problem.Detail, "secret with spaces") {
				t.Fatalf("unexpected alert problem: %+v, %v", problem, err)
			}
		} else {
			resp.Body.Close()
		}
		if resp.StatusCode != step.status {
			t.Fatalf("got HTTP %d, want %d", resp.StatusCode, step.status)
		}
	}
	result := consumer.PollRecords(run.ctx, 1)
	if err := result.Err(); err != nil {
		t.Fatal(err)
	}
	records := result.Records()
	if len(records) != 1 || string(records[0].Value) != payload ||
		string(records[0].Key) != fmt.Sprintf("%x", sha256.Sum256([]byte(hashInput))) {
		t.Fatalf("unexpected Kafka record: %+v", records)
	}
	run.waitForCompletedTask(t, dsn)
}
