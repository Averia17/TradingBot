package tests

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestJupiterResearchStartNotification(t *testing.T) {
	registry := strings.Repeat("a", 64)
	events := make(chan map[string]string, 8)
	var requests atomic.Int32
	outbox := startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var event map[string]string
		if r.Method != http.MethodPost || r.URL.Path != "/v1/operations/alerts" || json.NewDecoder(r.Body).Decode(&event) != nil {
			t.Error("invalid operations outbox request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		events <- event
		if requests.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
	}), "")
	api := startTradingAPI(t, "TRADINGBOT_DATABASE_URL="+database(t),
		"TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256="+registry,
		"TRADINGBOT_ALERT_URL="+outbox.url+"/v1/operations/alerts",
		"TRADINGBOT_ALERT_TOKEN="+strings.Repeat("a", 32))
	input := researchJob(t, time.Now().UTC().Truncate(time.Microsecond), 1)
	input["job_schema_version"] = "0.3"
	input["analysis_mode"] = "prepared_provider"
	input["strategy_profile"] = "jupiter_portfolio_v1"
	input["identity_registry"] = input["data_manifest"]
	input["security_bindings"] = []object{
		{"symbol": "TSLA", "security_id": "tesla"}, {"symbol": "NVDA", "security_id": "nvidia"},
	}
	api.request(t, http.MethodPost, jobsPath, input, http.StatusCreated)
	select {
	case event := <-events:
		t.Fatalf("queued research produced a start notification: %v", event)
	case <-time.After(1500 * time.Millisecond):
	}
	claim := claimInput()
	claim["analysis_mode"], claim["identity_registry_sha256"] = "prepared_provider", registry
	api.request(t, http.MethodPost, jobsPath+"/claim", claim, http.StatusOK)
	api.request(t, http.MethodPost, jobsPath+"/claim", claim, http.StatusOK)
	for range 2 {
		select {
		case event := <-events:
			if event["source"] != "trading-api" || event["code"] != "jupiter_research_started" || event["reference"] != jobID {
				t.Fatalf("unexpected operations event: %v", event)
			}
		case <-time.After(8 * time.Second):
			t.Fatal("Jupiter research start was not delivered to the outbox")
		}
	}
	select {
	case event := <-events:
		t.Fatalf("duplicate start notification after outbox acceptance: %v", event)
	case <-time.After(1500 * time.Millisecond):
	}
}

func TestJupiterResearchReport(t *testing.T) {
	const reportPath = "/v1/research/jupiter-reports/"
	registry := strings.Repeat("a", 64)
	schedulerToken, workerToken, reportToken := strings.Repeat("b", 64), strings.Repeat("c", 64), strings.Repeat("d", 64)
	api := startTradingAPI(t, "TRADINGBOT_DATABASE_URL="+database(t),
		"TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256="+registry,
		"TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN_FILE="+writeCredential(t, schedulerToken),
		"TRADINGBOT_RESEARCH_WORKER_TOKEN_FILE="+writeCredential(t, workerToken),
		"TRADINGBOT_TELEGRAM_JUPITER_REPORT_TOKEN_FILE="+writeCredential(t, reportToken))
	scheduler, worker, reader := api, api, api
	scheduler.token, worker.token, reader.token = schedulerToken, workerToken, reportToken

	at := time.Now().UTC().Truncate(time.Microsecond)
	input := researchJob(t, at, 1)
	input["job_schema_version"] = "0.3"
	input["analysis_mode"] = "prepared_provider"
	input["strategy_profile"] = "jupiter_portfolio_v1"
	input["identity_registry"] = input["data_manifest"]
	input["security_bindings"] = []object{
		{"symbol": "TSLA", "security_id": "tesla"},
		{"symbol": "NVDA", "security_id": "nvidia"},
	}
	scheduler.request(t, http.MethodPost, jobsPath, input, http.StatusCreated)
	api.request(t, http.MethodGet, reportPath+jobID, nil, http.StatusUnauthorized)
	scheduler.request(t, http.MethodGet, reportPath+jobID, nil, http.StatusUnauthorized)
	reader.request(t, http.MethodPost, jobsPath, input, http.StatusUnauthorized)
	reader.request(t, http.MethodGet, reportPath+jobID, nil, http.StatusNotFound)

	claim := claimInput()
	claim["analysis_mode"], claim["identity_registry_sha256"] = "prepared_provider", registry
	beforeClaim := time.Now().UTC()
	claimed := claimPortfolioRefresh(t, worker, claim)
	afterClaim := time.Now().UTC()
	completed := completePortfolioRefresh(t, worker, claimed.jobLease, claimed.Request, func(string) {}, func(result object) {
		reports := result["reports"].(map[string]map[string]string)
		market := decode[object](t, []byte(reports["NVDA"]["market_report"]))
		market["current_equity_price"] = object{
			"session": "pre", "status": "available", "currency": "USD", "price_usd": "169.25",
			"basis": "completed_minute_close", "observed_at": at.Add(-time.Minute),
		}
		raw := encode(t, market)
		reports["NVDA"]["market_report"] = string(raw)
		result["batch"].(object)["evidence_hashes"].(map[string]string)["NVDA:market_report"] =
			fmt.Sprintf("%x", sha256.Sum256(raw))
	})

	result := scheduler.request(t, http.MethodGet, jobsPath+"/"+jobID+"/result", nil, http.StatusOK)
	started, err := time.Parse(time.RFC3339Nano, result.header.Get("X-TradingBot-Research-Started-At"))
	if err != nil || started.Before(beforeClaim) || started.After(afterClaim) {
		t.Fatalf("result does not show the first worker lease: %v (%v)", started, err)
	}

	path := reportPath + jobID
	sections := readPortfolioViews(t, reader, path, true)
	assertReadablePaperSections(t, sections)
	for _, check := range []struct{ title, snippet string }{
		{"NVDA • Решение TradingAgents", "HOLD · 0 USD"},
		{"NVDA • Рынок", "Премаркет · закрытие минутного бара — 169.25 USD"},
		{"NVDA • Фундаментальные данные", "Uncited issuer filing"},
		{"NVDA • План пересмотра", "155.1234 USD"},
		{"TSLA • Решение TradingAgents", "Условие входа подтверждено."},
		{"Снимок портфеля Jupiter", "Кэш"},
		{"Что изменилось", "В архиве пока нет предыдущего завершённого анализа"},
	} {
		if !strings.Contains(sections[check.title], check.snippet) {
			t.Errorf("section %q omitted %q: %q", check.title, check.snippet, sections[check.title])
		}
	}
	assertPortfolioChartsOnPaths(t, reader, completed, []string{path})
}
