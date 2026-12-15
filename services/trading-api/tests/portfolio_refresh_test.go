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
	start := portfolioRefreshFixture(t, false, append(env, "TRADINGBOT_TELEGRAM_RESEARCH_WATCHLIST=NVDA=nvidia,TSLA=tesla")...)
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
	completePortfolioRefresh(t, worker, claimed.jobLease, claimed.Request, assertStage)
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
	restarted.request(t, http.MethodPost, fmt.Sprintf("%s/%d/ack", feed, completed.ID), nil, 204)
	api.request(t, http.MethodGet, feed, nil, 204)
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

func completePortfolioRefresh(t *testing.T, worker endpoint, lease jobLease, request object, assertStage func(string)) {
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
	result["reports"] = object{"NVDA": reports, "TSLA": reports}
	hashes := make(map[string]string, 2*len(reports))
	for _, symbol := range []string{"NVDA", "TSLA"} {
		for field, text := range reports {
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
	worker.request(t, http.MethodPost, path+"/complete", result, 201)
	worker.request(t, http.MethodPost, path+"/complete", result, 200)
}
