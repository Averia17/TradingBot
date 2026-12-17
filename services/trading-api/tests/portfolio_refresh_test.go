package tests

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"tradingbot/trading-api/internal/trading_api"
)

func TestPortfolioRefresh(t *testing.T) {
	api := startPortfolioRefresh(t)
	const path = trading_api.PortfolioRefreshPath

	t.Run("invalid_request_id", func(t *testing.T) {
		for _, request := range []object{{}, {"request_id": "not-a-uuid"}, {"request_id": "00000000-0000-0000-0000-000000000000"}} {
			reply := api.request(t, http.MethodPost, path, request, 400)
			requireError(t, reply, "invalid_refresh_request")
		}
	})
	t.Run("success", func(t *testing.T) {
		reply := api.request(t, http.MethodPost, path, object{"request_id": testID(90)}, 202)
		id := decode[struct {
			JobID string `json:"job_id"`
		}](t, reply.body).JobID
		job := decode[struct{ Status string }](t, api.request(t, http.MethodGet, path+"/"+id, nil, 200).body)
		if job.Status != "queued" {
			t.Fatalf("refresh status = %q, want queued", job.Status)
		}
	})
}

func TestPortfolioRefresh_NoTargets(t *testing.T) {
	api := startPortfolioRefresh(t)
	api.request(t, http.MethodPost, trading_api.PortfolioWatchlistPath, object{
		"schema_version": "1.0", "request_id": testID(92), "action": "remove", "symbol": "NVDA",
	}, http.StatusOK)
	reply := api.request(t, http.MethodPost, trading_api.PortfolioRefreshPath,
		object{"request_id": testID(93)}, http.StatusUnprocessableEntity)
	requireError(t, reply, "research_input_unavailable")
	problem := decode[struct{ Category, Reason, Action string }](t, reply.body)
	if problem.Category != "precondition" || problem.Reason != "research_no_targets" || problem.Action == "" {
		t.Fatalf("unexpected empty-target failure: %s", reply.body)
	}
}

func TestProductionPortfolioRefreshRunsAtStartupWithoutInterval(t *testing.T) {
	assertScheduledPortfolioRefresh(t, "TRADINGBOT_ENV=prod")
}

func TestPaperPortfolioRefreshRunsWhenScheduleEnabled(t *testing.T) {
	assertScheduledPortfolioRefresh(t, "TRADINGBOT_ENV=dev", "TRADINGBOT_PAPER_RESEARCH_SCHEDULE_ENABLED=true")
}

func assertScheduledPortfolioRefresh(t *testing.T, settings ...string) {
	t.Helper()
	env, createTopic := portfolioDispatchBroker(t)
	api := portfolioRefreshFixture(t, false, append(env, settings...)...)(nil)
	requestID := testID(201)
	// Wait through the worker's public jobs endpoint without submitting a refresh.
	worker := api
	worker.token = strings.Repeat("c", 64)
	collection := api.request(t, http.MethodGet, "/v1/research/portfolio-watchlist/collection", nil, 200)
	registry := decode[struct {
		IdentityRegistry struct{ SHA256 string } `json:"identity_registry"`
	}](t, collection.body)
	body := encode(t, object{"worker_id": workerID, "claim_id": requestID, "analysis_mode": "prepared_provider",
		"identity_registry_sha256": registry.IdentityRegistry.SHA256})
	worker.request(t, http.MethodPost, jobsPath+"/claim", body, http.StatusNoContent)
	createTopic()
	deadline := time.Now().Add(15 * time.Second)
	for {
		response, err := worker.do(t.Context(), http.MethodPost, jobsPath+"/claim", "application/json", body)
		if err != nil {
			t.Fatal(err)
		}
		if response.status == http.StatusOK {
			return
		}
		if response.status != http.StatusNoContent || time.Now().After(deadline) {
			t.Fatalf("no scheduled job at startup: HTTP %d %s", response.status, response.body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestScheduledPortfolioRefreshWaitsForExpiringJob(t *testing.T) {
	const path = trading_api.PortfolioRefreshPath
	const maxAge = 20 * time.Second
	env, createTopic := portfolioDispatchBroker(t)
	start := portfolioRefreshFixture(t, false, env...)
	api := start(nil)
	request := object{"request_id": testID(90)}
	before := time.Now()
	old := decode[struct {
		ID string `json:"job_id"`
	}](t, api.request(t, http.MethodPost, path, request, http.StatusAccepted).body)
	oldExpiresBy := time.Now().Add(maxAge)

	restarted := start([]string{"-max-research-age=" + maxAge.String()}, "TRADINGBOT_PAPER_RESEARCH_SCHEDULE_ENABLED=true")
	if time.Since(before) >= maxAge {
		t.Fatal("original job expired before the scheduler started")
	}
	collection := restarted.request(t, http.MethodGet, "/v1/research/portfolio-watchlist/collection", nil, 200)
	registry := decode[struct {
		IdentityRegistry struct{ SHA256 string } `json:"identity_registry"`
	}](t, collection.body)
	worker := restarted
	worker.token = strings.Repeat("c", 64)
	claim := claimInput()
	claim["analysis_mode"] = "prepared_provider"
	claim["identity_registry_sha256"] = registry.IdentityRegistry.SHA256
	worker.request(t, http.MethodPost, jobsPath+"/claim", claim, http.StatusNoContent)

	// Restore Kafka only after the queued job's original snapshot has expired.
	time.Sleep(time.Until(oldExpiresBy))
	createTopic()
	fresh := claimPortfolioRefresh(t, worker, claim)
	if fresh.JobID == old.ID {
		t.Fatalf("scheduler reused the expiring job %s", old.ID)
	}
	replay := restarted.request(t, http.MethodPost, path, request, http.StatusOK)
	if got := decode[struct {
		ID     string `json:"job_id"`
		Status string `json:"status"`
	}](t, replay.body); got.ID != old.ID || got.Status != "expired" {
		t.Fatalf("original request replay = %+v, want expired job %s", got, old.ID)
	}
}

func TestDevelopmentPortfolioRefreshRequiresManualRequest(t *testing.T) {
	env, createTopic := portfolioDispatchBroker(t)
	createTopic()
	api := portfolioRefreshFixture(t, false, append(env, "TRADINGBOT_ENV=dev")...)(nil)
	worker := api
	worker.token = strings.Repeat("c", 64)
	collection := api.request(t, http.MethodGet, "/v1/research/portfolio-watchlist/collection", nil, 200)
	registry := decode[struct {
		IdentityRegistry struct{ SHA256 string } `json:"identity_registry"`
	}](t, collection.body)
	claim := claimInput()
	claim["analysis_mode"] = "prepared_provider"
	claim["identity_registry_sha256"] = registry.IdentityRegistry.SHA256

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		response, err := worker.do(t.Context(), http.MethodPost, jobsPath+"/claim", "application/json", encode(t, claim))
		if err != nil || response.status != http.StatusNoContent {
			t.Fatalf("claim before manual refresh returned HTTP %d: %v", response.status, err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	reply := api.request(t, http.MethodPost, trading_api.PortfolioRefreshPath, object{"request_id": testID(90)}, 202)
	job := decode[struct {
		ID string `json:"job_id"`
	}](t, reply.body)
	if lease := claimPortfolioRefresh(t, worker, claim); lease.JobID != job.ID {
		t.Fatalf("worker leased %s, want manually requested %s", lease.JobID, job.ID)
	}
}

func TestPortfolioRefreshNotifications(t *testing.T) {
	const path = trading_api.PortfolioRefreshPath
	const feed = path + "/notifications"
	env, createTopic := portfolioDispatchBroker(t)
	createTopic()
	start := portfolioRefreshFixtureWithProfile(t, false, "jupiter_portfolio_v1",
		append(env, "TRADINGBOT_TELEGRAM_RESEARCH_WATCHLIST=NVDA=nvidia,TSLA=tesla")...)
	api := start(nil)
	unauthenticated := api
	unauthenticated.token = ""
	unauthenticated.request(t, http.MethodGet, feed, nil, 401)
	api.request(t, http.MethodGet, feed, nil, 204)

	type notification struct {
		Version string `json:"schema_version"`
		ID      int64  `json:"event_id"`
		JobID   string `json:"job_id"`
		Status  string `json:"status"`
		Stage   string `json:"stage"`
		Details *struct {
			StartedAt     time.Time `json:"started_at"`
			SnapshotAt    time.Time `json:"snapshot_at"`
			MarketAsOf    time.Time `json:"market_as_of"`
			Symbols       []string  `json:"symbols"`
			PolicyVersion string    `json:"policy_version"`
		} `json:"details"`
	}
	withDetails := func(api endpoint, path string) notification {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.url+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+api.token)
		req.Header.Set("X-TradingBot-Research-Details", "1")
		resp, err := api.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var event notification
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s returned HTTP %d", path, resp.StatusCode)
		}
		if err := json.NewDecoder(resp.Body).Decode(&event); err != nil {
			t.Fatal(err)
		}
		return event
	}
	request := object{"request_id": testID(90)}
	job := decode[notification](t, api.request(t, http.MethodPost, path, request, 202).body)
	api.request(t, http.MethodPost, path, object{"request_id": testID(91)}, 202)
	api.request(t, http.MethodGet, feed, nil, 204)
	collection := api.request(t, http.MethodGet, "/v1/research/portfolio-watchlist/collection", nil, 200)
	registry := decode[struct {
		IdentityRegistry struct{ SHA256 string } `json:"identity_registry"`
	}](t, collection.body)
	worker := api
	worker.token = strings.Repeat("c", 64)
	claim := claimInput()
	claim["analysis_mode"] = "prepared_provider"
	claim["identity_registry_sha256"] = registry.IdentityRegistry.SHA256
	var claimed claimedRefresh
	beforeClaim := time.Now()
	for range 2 {
		claimed = claimPortfolioRefresh(t, worker, claim)
		if claimed.JobID != job.JobID || claimed.Attempt != 1 {
			t.Fatalf("unexpected lease %+v", claimed.jobLease)
		}
	}
	afterClaim := time.Now()
	legacy := decode[notification](t, api.request(t, http.MethodGet, feed, nil, 200).body)
	event := withDetails(api, feed)
	if event.Version != "1.0" || event.ID <= 0 || event.ID != legacy.ID || legacy.Details != nil ||
		event.JobID != job.JobID || event.Status != "leased" {
		t.Fatalf("unexpected start event %+v", event)
	}
	d := event.Details
	snapshotAt, _ := time.Parse(time.RFC3339Nano, claimed.Request["portfolio"].(map[string]any)["as_of"].(string))
	if d == nil || !slices.Equal(d.Symbols, []string{"NVDA", "TSLA"}) || d.PolicyVersion != "fixture-v1" ||
		!d.SnapshotAt.Equal(snapshotAt) || d.MarketAsOf.IsZero() || d.MarketAsOf.After(d.SnapshotAt) ||
		d.StartedAt.Before(beforeClaim.Add(-time.Second)) || d.StartedAt.After(afterClaim.Add(time.Second)) {
		t.Fatalf("unexpected analysis details %+v", d)
	}
	assertStage := func(want string) {
		t.Helper()
		status := withDetails(api, path+"/"+job.JobID)
		if status.Status != "leased" || status.Stage != want || !reflect.DeepEqual(status.Details, d) {
			t.Fatalf("status = %+v, want leased with details and stage %q", status, want)
		}
	}
	assertStage("preparing_inputs")
	completedAt := completePortfolioRefresh(t, worker, claimed.jobLease, claimed.Request, assertStage)
	restarted := start(nil)
	if replay := withDetails(restarted, feed); !reflect.DeepEqual(replay, event) {
		t.Fatalf("pending start after restart = %+v, want %+v", replay, event)
	}
	ack := fmt.Sprintf("%s/%d/ack", feed, event.ID)
	unauthenticated.request(t, http.MethodPost, ack, nil, 401)
	restarted.request(t, http.MethodPost, ack, nil, 204)
	restarted.request(t, http.MethodPost, ack, nil, 204)
	completed := withDetails(restarted, feed)
	if completed.Version != "1.0" || completed.ID <= event.ID || completed.JobID != job.JobID ||
		completed.Status != "completed" || completed.Details != nil {
		t.Fatalf("unexpected completion event %+v", completed)
	}
	report := api.request(t, http.MethodGet, path+"/"+completed.JobID, nil, 200)
	assertBrief := func(body []byte) {
		t.Helper()
		if !strings.Contains(string(body), "Ожидаемая отчётность Yahoo") {
			t.Fatalf("full report missing estimated earnings: %s", body)
		}
		var payload struct {
			Sections []struct{ Title, Text string }
		}
		if err := json.Unmarshal(body, &payload); err != nil || len(payload.Sections) == 0 {
			t.Fatalf("missing report sections: %s (%v)", body, err)
		}
		brief := payload.Sections[0]
		buy, hold := strings.Index(brief.Text, "🟢 TSLA · BUY"), strings.Index(brief.Text, "NVDA · HOLD")
		if brief.Title != "Краткий анализ" || buy < 0 || hold <= buy || !strings.Contains(brief.Text, "Условие входа подтверждено.") {
			t.Fatalf("unexpected brief: %+v", brief)
		}
	}
	completedReport := decode[struct{ Report json.RawMessage }](t, report.body)
	assertBrief(completedReport.Report)
	saved := restarted.request(t, http.MethodGet, trading_api.PortfolioResearchPath, nil, 200)
	assertBrief(saved.body)
	assertPortfolioPriceChart(t, restarted, completed.JobID, completedAt, completedReport.Report, saved.body)
	restarted.request(t, http.MethodPost, fmt.Sprintf("%s/%d/ack", feed, completed.ID), nil, 204)
	api.request(t, http.MethodGet, feed, nil, 204)

	if strings.Contains(string(saved.body), "Что изменилось") || strings.Contains(string(completedReport.Report), "План пересмотра") {
		t.Fatal("old clients received opt-in research views")
	}
	firstViews := readPortfolioViews(t, restarted, path+"/"+completed.JobID, false)
	if _, exists := firstViews["NVDA • Источники решения"]; exists {
		t.Fatal("an opted-in views client received sources without requesting them")
	}
	sourceViews := readPortfolioViews(t, restarted, path+"/"+completed.JobID, true)
	sources := sourceViews["NVDA • Источники решения"]
	sourceDate := snapshotAt.AddDate(0, 0, -2).In(time.FixedZone("МСК", 3*60*60)).Format("02.01.2006")
	for _, value := range []string{
		"NVDA · Рынок", "NVDA · Новости", "TSLA · Фундаментальные данные", "Опубликовано " + sourceDate,
		"Issuer release", "https://ir.example.test/news/release?item=98", "https://market.example.test/history/NVDA",
		"Форма 10-Q", "Подано " + snapshotAt.AddDate(0, 0, -4).Format("02.01.2006"), "https://filings.example.test/tsla/10q.htm",
		"Archive item without a public link",
	} {
		if !strings.Contains(sources, value) {
			t.Fatalf("decision sources omitted %q: %q", value, sources)
		}
	}
	for _, leaked := range []string{"NVDA · Фундаментальные данные", "Uncited issuer filing", "Future release", "Other security release", "fixture-credential", "ftp://"} {
		if strings.Contains(sources, leaked) {
			t.Fatalf("decision sources included %q: %q", leaked, sources)
		}
	}
	if strings.Count(sources, "NVDA · Новости") != 1 {
		t.Fatalf("cited news section was duplicated: %q", sources)
	}
	archiveViews := readPortfolioViews(t, restarted, trading_api.PortfolioResearchPath, true)
	assertReadablePaperSections(t, sourceViews)
	assertReadablePaperSections(t, archiveViews)
	if archiveViews["NVDA • Источники решения"] != sources {
		t.Fatal("latest saved report and completed analysis returned different citations")
	}
	for _, value := range []string{"Дополнительная проверка предложена моделью", "Цена закрытия регулярной сессии ≥ 155.1234 USD", "1 мин 30 с", "интервал 5 мин", "Условия отмены тезиса"} {
		if !strings.Contains(firstViews["NVDA • План пересмотра"], value) {
			t.Fatalf("review plan omitted %q: %q", value, firstViews["NVDA • План пересмотра"])
		}
	}
	if !strings.Contains(firstViews["TSLA • План пересмотра"], "Горизонт пересмотра по модели — 48 ч") ||
		!strings.Contains(firstViews["Что изменилось"], "нет предыдущего") {
		t.Fatalf("unexpected first report views: %+v", firstViews)
	}
	second := decode[notification](t, restarted.request(t, http.MethodPost, path, object{"request_id": testID(93)}, 202).body)
	claim["claim_id"] = testID(94)
	secondClaim := claimPortfolioRefresh(t, worker, claim)
	if secondClaim.JobID != second.JobID || second.JobID == completed.JobID {
		t.Fatalf("second analysis was not admitted as a new job: %+v", secondClaim)
	}
	completePortfolioRefresh(t, worker, secondClaim.jobLease, secondClaim.Request, func(string) {}, func(result object) {
		intents := result["batch"].(object)["intents"].([]any)
		hold, buy := intents[0].(object), intents[1].(object)
		hold["notional_usd"], hold["thesis"] = "0.00", []string{"Поддержка подтверждена новой сессией."}
		buy["action"], buy["notional_usd"], buy["confidence"], buy["expected_return_pct"] = "HOLD", "0", nil, nil
		buy["thesis"] = []string{"Вход отложен до подтверждения уровня."}
		buy["evidence_ids"] = []string{}
		result["metadata"].(object)["portfolio_trade_risk"] = object{"status": "no_proposed_trade"}
	})
	currentViews := readPortfolioViews(t, restarted, trading_api.PortfolioResearchPath, true)
	if !strings.Contains(currentViews["TSLA • Источники решения"], "не указал источники") {
		t.Fatalf("unexpected view for an uncited HOLD: %+v", currentViews["TSLA • Источники решения"])
	}
	changes := currentViews["Что изменилось"]
	for _, expected := range []string{"TSLA · BUY → HOLD · 20 → 0 USD", "Вход отложен до подтверждения уровня.", "Обновились тезисы\n• NVDA · HOLD"} {
		if !strings.Contains(changes, expected) {
			t.Fatalf("comparison omitted %q: %q", expected, changes)
		}
	}
	if older := readPortfolioViews(t, restarted, path+"/"+completed.JobID, true); older["Что изменилось"] != firstViews["Что изменилось"] ||
		older["NVDA • Источники решения"] != sources {
		t.Fatal("views for an older job used a newer analysis")
	}
}

func readPortfolioViews(t *testing.T, api endpoint, path string, sources bool) map[string]string {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+api.token)
	req.Header.Set("X-TradingBot-Research-Views", "1")
	if sources {
		req.Header.Set("X-TradingBot-Research-Sources", "1")
	}
	resp, err := api.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	type viewsReport struct {
		Sections []struct{ Title, Text string }
	}
	var payload struct {
		viewsReport
		Report viewsReport `json:"report"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned HTTP %d: %v", path, resp.StatusCode, err)
	}
	sections := make(map[string]string)
	for _, section := range append(payload.Sections, payload.Report.Sections...) {
		sections[section.Title] = section.Text
	}
	return sections
}

func assertPortfolioPriceChart(t *testing.T, api endpoint, jobID string, completedAt time.Time, legacy ...[]byte) {
	t.Helper()
	for _, report := range legacy {
		if strings.Contains(string(report), `"price_chart"`) {
			t.Fatal("report sent chart data to a client without chart support")
		}
	}
	assertPortfolioChartsOnPaths(t, api, completedAt, []string{trading_api.PortfolioResearchPath, trading_api.PortfolioRefreshPath + "/" + jobID})
}

func assertPortfolioChartsOnPaths(t *testing.T, api endpoint, completedAt time.Time, paths []string) {
	t.Helper()
	var previous [][]string
	for _, path := range paths {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.url+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+api.token)
		req.Header.Set("X-TradingBot-Research-Charts", "1")
		resp, err := api.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		type priceChart struct {
			CompletedAt time.Time  `json:"completed_at"`
			Closes      [][]string `json:"closes"`
		}
		type chartReport struct {
			Sections []struct {
				Title      string      `json:"title"`
				PriceChart *priceChart `json:"price_chart"`
			} `json:"sections"`
		}
		var payload struct {
			chartReport
			Report chartReport `json:"report"`
		}
		err = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s returned HTTP %d: %v", path, resp.StatusCode, err)
		}
		sections := append(payload.Sections, payload.Report.Sections...)
		var chart *priceChart
		for _, section := range sections {
			if section.Title == "NVDA • Рынок" {
				chart = section.PriceChart
			} else if section.PriceChart != nil {
				t.Fatalf("unexpected chart in %s", section.Title)
			}
		}
		if chart == nil || !chart.CompletedAt.Equal(completedAt) || len(chart.Closes) != 60 ||
			len(chart.Closes[0]) != 2 || chart.Closes[0][1] != "105.12345678" ||
			len(chart.Closes[59]) != 2 || chart.Closes[59][1] != "164.12345678" {
			t.Fatalf("GET %s did not return the last 60 archived closes and durable completion time: %+v", path, chart)
		}
		if previous != nil && !reflect.DeepEqual(previous, chart.Closes) {
			t.Fatal("saved report and completed job returned different price history")
		}
		previous = chart.Closes
	}
}

func TestPortfolioRefreshNotifications_ExpiredSnapshot(t *testing.T) {
	const path = trading_api.PortfolioRefreshPath
	const feed = path + "/notifications"
	env, createTopic := portfolioDispatchBroker(t)
	createTopic()
	start := portfolioRefreshFixture(t, false, env...)
	api := start(nil)
	job := decode[struct {
		ID string `json:"job_id"`
	}](t, api.request(t, http.MethodPost, path, object{"request_id": testID(92)}, 202).body)
	collection := api.request(t, http.MethodGet, "/v1/research/portfolio-watchlist/collection", nil, 200)
	registry := decode[struct {
		IdentityRegistry struct{ SHA256 string } `json:"identity_registry"`
	}](t, collection.body)
	restarted := start([]string{"-max-research-age=1ns"})
	worker := restarted
	worker.token = strings.Repeat("c", 64)
	claim := claimInput()
	claim["analysis_mode"] = "prepared_provider"
	claim["identity_registry_sha256"] = registry.IdentityRegistry.SHA256

	statusPath := path + "/" + job.ID
	deadline := time.Now().Add(10 * time.Second)
	for {
		worker.request(t, http.MethodPost, jobsPath+"/claim", claim, http.StatusNoContent)
		if decode[struct{ Status string }](t, api.request(t, http.MethodGet, statusPath, nil, 200).body).Status == "expired" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("snapshot did not expire after dispatch and claim")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, route := range []string{statusPath, feed} {
		for _, includeReason := range []bool{false, true} {
			request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, restarted.url+route, nil)
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Authorization", "Bearer "+restarted.token)
			request.Header.Set("X-TradingBot-Research-Details", "1")
			if includeReason {
				request.Header.Set("X-TradingBot-Research-Stop-Reason", "1")
			}
			response, err := restarted.client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			var body struct {
				Status string `json:"status"`
				Reason string `json:"stop_reason"`
			}
			err = json.NewDecoder(response.Body).Decode(&body)
			response.Body.Close()
			want := ""
			if includeReason {
				want = "research_snapshot_expired"
			}
			if err != nil || response.StatusCode != 200 || body.Status != "expired" || body.Reason != want {
				t.Fatalf("GET %s with stop reason %v: HTTP %d, %+v, %v", route, includeReason, response.StatusCode, body, err)
			}
		}
	}
}

type claimedRefresh struct {
	jobLease
	Request object `json:"request"`
}

func claimPortfolioRefresh(t *testing.T, worker endpoint, input object) claimedRefresh {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	body := encode(t, input)
	for {
		response, err := worker.do(t.Context(), http.MethodPost, jobsPath+"/claim", "application/json", body)
		if err != nil {
			t.Fatal(err)
		}
		if response.status == http.StatusOK {
			return decode[claimedRefresh](t, response.body)
		}
		if response.status != http.StatusNoContent || time.Now().After(deadline) {
			t.Fatalf("claim portfolio job: HTTP %d %s", response.status, response.body)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func portfolioDispatchBroker(t *testing.T) ([]string, func()) {
	t.Helper()
	brokers := os.Getenv("TRADINGBOT_TEST_KAFKA_BROKERS")
	if brokers == "" {
		t.Skip("set TRADINGBOT_TEST_KAFKA_BROKERS to run the portfolio dispatch integration")
	}
	client, err := kgo.NewClient(kgo.SeedBrokers(strings.Split(brokers, ",")...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	topic := "integration.portfolio-dispatch." + strings.ToLower(rand.Text())
	return []string{"TRADINGBOT_RESEARCH_KAFKA_BROKERS=" + brokers, "TRADINGBOT_RESEARCH_KAFKA_TOPIC=" + topic}, func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		request := kmsg.NewPtrCreateTopicsRequest()
		request.Topics = []kmsg.CreateTopicsRequestTopic{{Topic: topic, NumPartitions: 1, ReplicationFactor: 1}}
		response, err := request.RequestWith(ctx, client)
		if err != nil || len(response.Topics) != 1 || response.Topics[0].ErrorCode != 0 {
			t.Fatalf("create portfolio dispatch topic: %+v %v", response, err)
		}
	}
}

func completePortfolioRefresh(t *testing.T, worker endpoint, lease jobLease, request object, assertStage func(string), edit ...func(object)) time.Time {
	t.Helper()
	const provider, model = "openai", "fixture-provider"
	path := jobsPath + "/" + lease.JobID
	callID := testID(92)
	worker.request(t, http.MethodPost, path+"/authorize-call",
		object{"worker_id": workerID, "lease_token": lease.Token, "call_id": callID}, 201)
	assertStage("awaiting_provider")
	call := object{
		"run_id": callID, "provider": provider, "model": model, "role": "portfolio_allocator",
		"status": "completed", "started_at": time.Now().UTC(), "usage_source": "unavailable",
		"input_tokens": nil, "output_tokens": nil, "cache_read_tokens": nil,
		"cache_write_tokens": nil, "reasoning_tokens": nil,
	}
	worker.request(t, http.MethodPost, path+"/record-call", object{
		"call_usage_schema_version": "0.2", "worker_id": workerID, "lease_token": lease.Token, "call": call,
	}, 201)
	assertStage("provider_finished")

	now := time.Now().UTC()
	result := researchResult(t, now, lease.Token)
	result["result_schema_version"] = "0.4"
	batch := result["batch"].(object)
	portfolio := request["portfolio"].(object)
	batch["portfolio_snapshot_id"], batch["as_of"] = portfolio["snapshot_id"], portfolio["as_of"]
	reports := map[string]string{
		"market_report": fmt.Sprintf(`{"records":[{"provider":"yahoo-finance","record_id":"completed-daily-technical","payload":{"earnings_calendar":{"status":"provider_estimate","dates":[%q]}}}]}`,
			now.AddDate(0, 0, 7).Format(time.DateOnly)),
		"fundamentals_report": "Fixture fundamentals", "news_report": "Fixture news",
	}
	snapshot, err := time.Parse(time.RFC3339, portfolio["as_of"].(string))
	if err != nil {
		t.Fatal(err)
	}
	closing := snapshot.AddDate(0, 0, -1)
	var prices [][]string
	for i := range 65 {
		prices = append(prices, []string{closing.AddDate(0, 0, i-64).Format(time.DateOnly), fmt.Sprintf("%d.12345678", 100+i)})
	}
	marketRecord := object{
		"kind": "bar", "symbol": "NVDA", "provider": "yahoo-finance", "record_id": "completed-daily-technical",
		"event_time": closing, "available_at": closing.Add(time.Hour), "ingested_at": snapshot.Add(-time.Hour),
		"payload": object{
			"currency": "USD", "event_time_basis": "daily_bar_label", "session_date": closing.Format(time.DateOnly),
			"yahoo_adjusted_closes": prices,
			"source_url":            "https://market.example.test/history/NVDA",
			"open":                  "160.00",
			"high":                  "165.00",
			"low":                   "159.00",
			"close":                 "164.12345678",
			"volume":                1234567,
			"indicators":            object{"rsi14": "54.10", "sma50": "157.32"},
		},
	}
	lastTrade := object{
		"kind": "bar", "symbol": "NVDA", "provider": "yahoo-finance", "record_id": "market-price",
		"event_time": snapshot.Add(-time.Minute), "available_at": snapshot, "ingested_at": snapshot,
		"payload": object{"currency": "USD", "quote_type": "regular_market_last_trade", "price_usd": "167.90"},
	}
	futureRecord := object{}
	for k, v := range marketRecord {
		futureRecord[k] = v
	}
	futureRecord["ingested_at"] = snapshot.Add(time.Second)
	futureRecord["payload"] = object{
		"currency": "USD", "event_time_basis": "daily_bar_label", "session_date": closing.Format(time.DateOnly),
		"close":                 "999.99999",
		"yahoo_adjusted_closes": [][]string{{prices[0][0], "1.00000000"}, {prices[64][0], "2.00000000"}},
	}
	market, err := json.Marshal(object{"records": []object{marketRecord, futureRecord, lastTrade}})
	if err != nil {
		t.Fatal(err)
	}
	nvda := map[string]string{"market_report": string(market), "fundamentals_report": reports["fundamentals_report"], "news_report": reports["news_report"]}
	addFixtureDecisionSources(t, snapshot, nvda, reports)
	resultReports := map[string]map[string]string{"NVDA": nvda, "TSLA": reports}
	result["reports"] = resultReports
	hashes := make(map[string]string, 2*len(reports))
	for _, symbol := range []string{"NVDA", "TSLA"} {
		for field, text := range resultReports[symbol] {
			hashes[symbol+":"+field] = fmt.Sprintf("%x", sha256.Sum256([]byte(text)))
		}
	}
	batch["evidence_hashes"] = hashes
	intents := batch["intents"].([]any)
	buy := intents[0].(object)
	buy["action"], buy["notional_usd"] = "BUY", "20"
	buy["confidence"], buy["expected_return_pct"] = 0.6, 2
	buy["horizon"] = object{"min_hours": 24, "max_hours": 72, "review_after_hours": 48}
	buy["thesis"] = []string{"Условие входа подтверждено."}
	intents[1].(object)["evidence_ids"] = []string{"NVDA:market_report", "NVDA:news_report", "TSLA:fundamentals_report", "NVDA:news_report"}
	if request["strategy_profile"] == "jupiter_portfolio_v1" {
		intents[1].(object)["follow_up"] = object{"source": "session_close", "price_operator": "at_or_above", "price_usd": "155.1234",
			"delay_seconds": 90, "interval_seconds": 300, "max_checks": 3}
	}
	batch["intents"] = []any{intents[1], buy}
	result["metadata"] = object{
		"source_mode": "prepared_archive_research", "alpha_measured": false, "intraday_pit_verified": false,
		"llm_calls": 1, "input_tokens": 0, "output_tokens": 0, "missing_usage_calls": 1, "usd_cost": nil,
		"portfolio_trade_risk": object{"status": "insufficient_shared_history"},
		"provenance": object{
			"job_id": lease.JobID, "attempt": lease.Attempt, "policy_version": request["policy_version"],
			"data_manifest": request["data_manifest"], "identity_registry": request["identity_registry"],
			"security_bindings": request["security_bindings"], "projected_snapshot_sha256": strings.Repeat("a", 64),
			"worker_version": "fixture-v1", "upstream_version": "fixture-v1", "upstream_sha": strings.Repeat("b", 40),
			"config_sha256": strings.Repeat("c", 64), "model_provider": provider, "model_id": model,
			"archive_source_mode": "local_archive",
		},
	}
	for _, editResult := range edit {
		editResult(result)
	}
	completed := worker.request(t, http.MethodPost, path+"/complete", result, 201)
	worker.request(t, http.MethodPost, path+"/complete", result, 200)
	return decode[struct {
		CompletedAt time.Time `json:"completed_at"`
	}](t, completed.body).CompletedAt
}

func addFixtureDecisionSources(t *testing.T, snapshot time.Time, nvda, tsla map[string]string) {
	t.Helper()
	newsDay := snapshot.AddDate(0, 0, -2)
	filingDay := snapshot.AddDate(0, 0, -4)
	record := func(symbol, kind, id string, at time.Time, payload object) object {
		return object{"symbol": symbol, "kind": kind, "record_id": id, "provider": "fixture-issuer", "event_time": at,
			"available_at": at, "ingested_at": at.Add(time.Minute), "payload": payload}
	}
	pack := func(records ...object) string {
		return string(encode(t, object{"records": records}))
	}
	nvda["news_report"] = pack(
		record("NVDA", "news", "issuer-release", newsDay, object{"headline": "Issuer release", "timestamp_kind": "rss_pub_date",
			"summary": "Результаты &amp; прогноз.\nПодробности в релизе.", "url": "https://ir.example.test/news/release?item=98"}),
		record("NVDA", "news", "link-missing", newsDay.Add(-time.Hour), object{"headline": "Archive item without a public link", "url": "ftp://ir.example.test/publication"}),
		record("NVDA", "news", "unsafe-link", newsDay, object{"headline": "Archive item with private URL", "url": "https://ir.example.test/article?api_key=fixture-credential"}),
		record("NVDA", "news", "future-release", snapshot.Add(time.Minute), object{"headline": "Future release"}),
		record("TSLA", "news", "other-release", newsDay, object{"headline": "Other security release"}),
	)
	periodEnd := filingDay.AddDate(0, 0, -15).Format(time.DateOnly)
	nvda["fundamentals_report"] = pack(record("NVDA", "filing", "uncited", filingDay, object{
		"title": "Uncited issuer filing", "form": "10-Q", "filing_date": filingDay.Format(time.DateOnly), "statement_period_end": periodEnd,
		"source_url": "https://filings.example.test/nvda/10q.htm",
		"statement_facts": []object{
			{"concept": "Revenues", "unit": "USD", "value": "23000000000.125", "period_start": filingDay.AddDate(0, -3, -14).Format(time.DateOnly), "period_end": periodEnd},
			{"concept": "NetIncomeLoss", "unit": "USD", "value": "-1200500", "period_start": filingDay.AddDate(0, -6, -14).Format(time.DateOnly), "period_end": periodEnd},
			{"concept": "Assets", "unit": "USD", "value": "100000000000", "period_end": periodEnd},
		},
	}))
	tsla["fundamentals_report"] = pack(record("TSLA", "filing", "tsla-quarter", filingDay, object{
		"form": "10-Q", "filing_date": filingDay.Format(time.DateOnly), "source_url": "https://filings.example.test/tsla/10q.htm",
	}))
}

func assertReadablePaperSections(t *testing.T, sections map[string]string) {
	t.Helper()
	for section, want := range map[string][]string{
		"NVDA • Рынок": {"167.90 USD", "Закрытие — 164.12345678 USD", "Объём — 1 234 567 акций", "RSI (14) — 54.10"},
		"NVDA • Фундаментальные данные": {"Uncited issuer filing", "10-Q", "Выручка — 23 000 000 000.125 USD", "Чистая прибыль — -1 200 500 USD",
			"Активы — 100 000 000 000 USD", "Баланс на ", "https://filings.example.test/nvda/10q.htm"},
		"NVDA • Новости": {"Issuer release", "Опубликовано ", "Результаты & прогноз. Подробности в релизе.", "https://ir.example.test/news/release?item=98"},
		"TSLA • Новости": {"В сохранённом снимке нет данных для этого раздела."},
	} {
		body := sections[section]
		for _, snippet := range want {
			if !strings.Contains(body, snippet) {
				t.Errorf("%s omitted %q: %.350s", section, snippet, body)
			}
		}
		for _, snippet := range []string{`{"records"`, "yahoo_adjusted_closes", "statement_facts", `\n`, "999.99999", "Future release", "Other security release", "fixture-credential", "ftp://", "Fixture news"} {
			if strings.Contains(body, snippet) {
				t.Errorf("%s exposed raw or unavailable data %q", section, snippet)
			}
		}
	}
}
