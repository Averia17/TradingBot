package tests

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"tradingbot/trading-api/internal/contract"
)

type object = map[string]any

func researchPortfolio(t *testing.T, at time.Time) object {
	t.Helper()
	portfolio := decode[object](t, fixture(t, "valid-portfolio"))
	portfolio["as_of"] = at
	return portfolio
}

func researchJob(t *testing.T, at time.Time, calls int) object {
	t.Helper()
	return object{
		"job_schema_version": "0.1", "job_id": jobID, "portfolio": researchPortfolio(t, at),
		"requested_symbols": []string{"TSLA", "NVDA"}, "policy_version": "test-1", "max_llm_calls": calls,
		"data_manifest": object{"ref": "test/manifest.json", "sha256": strings.Repeat("a", 64)},
	}
}

func researchResult(t *testing.T, at time.Time, lease string) object {
	t.Helper()
	result := decode[object](t, fixture(t, "valid-result-request"))
	result["lease_token"] = lease
	batch := result["batch"].(object)
	batch["as_of"], batch["created_at"], batch["expires_at"] = at, at, at.Add(30*time.Minute)
	return result
}

func TestPortfolioTradeRiskContract(t *testing.T) {
	metrics := object{"annualized_volatility_pct": 10.25, "max_drawdown_pct": -3.50}
	comparison := object{
		"status": "available", "from_date": "2026-10-12", "to_date": "2026-11-18", "returns": 26,
		"before": metrics, "after": metrics,
	}
	var risk contract.PortfolioTradeRisk
	if err := contract.Decode(encode(t, comparison), contract.PortfolioTradeRiskOutput, &risk); err != nil {
		t.Fatal(err)
	}
	batch := contract.Batch{
		AsOf:    time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC),
		Intents: []contract.Intent{{Symbol: "NVDA", Action: "BUY"}},
	}
	if !risk.MatchesBatch(batch, contract.Portfolio{}) {
		t.Fatal("comparison rejected for the proposed trade and snapshot")
	}
	batch.Intents[0].Action = "HOLD"
	if risk.MatchesBatch(batch, contract.Portfolio{}) {
		t.Fatal("trade comparison accepted for a batch without trades")
	}
	comparison["after"] = object{"annualized_volatility_pct": 10.25, "max_drawdown_pct": 3.50}
	if err := contract.Decode(encode(t, comparison), contract.PortfolioTradeRiskOutput, &risk); err == nil {
		t.Fatal("positive drawdown accepted")
	}
}

func TestPreparedResearchStrategyProfile(t *testing.T) {
	request := researchJob(t, time.Now().UTC(), 1)
	request["job_schema_version"] = "0.3"
	request["analysis_mode"] = "prepared_provider"
	request["identity_registry"] = request["data_manifest"]
	request["security_bindings"] = []object{
		{"symbol": "TSLA", "security_id": "tesla"}, {"symbol": "NVDA", "security_id": "nvidia"},
	}
	for _, profile := range []string{"swing_3d_v1", "swing_3d_early_entry_v1", "jupiter_portfolio_v1", "unknown"} {
		t.Run(profile, func(t *testing.T) {
			request["strategy_profile"] = profile
			raw := encode(t, request)
			var decoded object
			err := contract.Decode(raw, contract.ResearchProviderJob, &decoded)
			if profile == "unknown" {
				if err == nil {
					t.Fatal("accepted unknown strategy profile")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var settings struct {
				Profile contract.ResearchStrategyProfile `json:"strategy_profile"`
			}
			if err := json.Unmarshal(raw, &settings); err != nil {
				t.Fatal(err)
			}
			if settings.Profile == contract.JupiterPortfolioProfile {
				batch := contract.Batch{Intents: []contract.Intent{{Action: "BUY", Horizon: contract.Horizon{Max: 96}}}}
				if settings.Profile.AllowsEntries(batch) {
					t.Fatal("accepted a portfolio entry without a review time")
				}
				batch.Intents[0].Horizon.ReviewAfterHours = new(48)
				if !settings.Profile.AllowsEntries(batch) {
					t.Fatal("rejected the model's single 96-hour entry with a review time")
				}
				batch.Intents = append(batch.Intents, batch.Intents[0])
				if settings.Profile.AllowsEntries(batch) {
					t.Fatal("accepted two trades for a single-trade portfolio")
				}
				return
			}
			batch := contract.Batch{Intents: []contract.Intent{{Action: "BUY", Horizon: contract.Horizon{Max: 72}}}}
			if !settings.Profile.AllowsEntries(batch) {
				t.Fatal("rejected a 72-hour entry")
			}
			batch.Intents[0].Horizon.Max = 73
			if settings.Profile.AllowsEntries(batch) {
				t.Fatal("accepted a 73-hour entry")
			}
			batch.Intents[0].Action = "HOLD"
			if !settings.Profile.AllowsEntries(batch) {
				t.Fatal("rejected a longer HOLD")
			}
		})
	}
}

func TestResearchValidation(t *testing.T) {
	api := startService(t, serviceConfig{})
	const path = "/v1/research/validate"
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	result := researchResult(t, at, "")
	good := object{"batch": result["batch"], "portfolio": researchPortfolio(t, at), "requested_symbols": []string{"TSLA", "NVDA"}}
	t.Run("success", func(t *testing.T) {
		reply := api.request(t, http.MethodPost, path, good, 200)
		if !decode[struct{ Valid bool }](t, reply.body).Valid {
			t.Fatalf("validation response = %s", reply.body)
		}
	})
	for _, tc := range []struct {
		action   string
		notional string
		held     bool
	}{
		{"BUY", "100", false},
		{"ADD", "40", true},
		{"SELL", "110", true},
		{"REDUCE", "50", true},
	} {
		t.Run(tc.action, func(t *testing.T) {
			batch := researchResult(t, at, "")["batch"].(object)
			intent := batch["intents"].([]any)[0].(object)
			intent["action"], intent["notional_usd"] = tc.action, tc.notional
			intent["confidence"], intent["expected_return_pct"] = 0.8, -2.0
			if tc.action != "SELL" {
				intent["horizon"].(object)["review_after_hours"] = 24
			}
			portfolio := researchPortfolio(t, at)
			if tc.held {
				portfolio["positions"] = []object{{
					"symbol": "TSLA", "instrument_id": "fixture:TSLA", "quantity": "1", "mark_price_usd": "110",
				}}
			}
			input := object{"batch": batch, "portfolio": portfolio, "requested_symbols": []string{"TSLA", "NVDA"}}
			api.request(t, http.MethodPost, path, input, 200)
			intent["expected_return_pct"] = nil
			requireError(t, api.request(t, http.MethodPost, path, input, 422), "invalid_batch")
		})
	}
	for _, tc := range []struct {
		name        string
		body        []byte
		contentType string
		status      int
		code        string
	}{
		{"empty_body", nil, "application/json", 400, "invalid_request"},
		{"invalid_content_type", encode(t, good), "text/plain", 415, "unsupported_content_type"},
		{"body_too_large", bytes.Repeat([]byte{' '}, 256*1024+1), "application/json", 413, "body_too_large"},
		{"invalid_duplicate_field", []byte(`{"batch":{},"batch":{}}`), "application/json", 400, "invalid_request"},
		{"invalid_numeric_money", bytes.Replace(encode(t, good), []byte(`"cash_usd":"1000"`), []byte(`"cash_usd":1000`), 1), "application/json", 422, "invalid_portfolio"},
		{"invalid_execution_mode", bytes.Replace(encode(t, good), []byte(`"execution_mode":"research"`), []byte(`"execution_mode":"live"`), 1), "application/json", 422, "invalid_batch"},
		{"invalid_duplicate_symbol", bytes.Replace(encode(t, good), []byte(`["TSLA","NVDA"]`), []byte(`["TSLA","TSLA"]`), 1), "application/json", 422, "invalid_requested_symbols"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reply, err := api.do(t.Context(), http.MethodPost, path, tc.contentType, tc.body)
			if err != nil || reply.status != tc.status {
				t.Fatalf("validation = %d %s, %v, want %d", reply.status, reply.body, err, tc.status)
			}
			requireError(t, reply, tc.code)
		})
	}
	t.Run("expired_batch", func(t *testing.T) {
		past := at.Add(-40 * time.Minute)
		batch := researchResult(t, past, "")["batch"]
		input := object{"batch": batch, "portfolio": researchPortfolio(t, past), "requested_symbols": []string{"TSLA", "NVDA"}}
		requireError(t, api.request(t, http.MethodPost, path, input, 422), "invalid_batch")
	})
}

type jobLease struct {
	JobID   string `json:"job_id"`
	Token   string `json:"lease_token"`
	Attempt int    `json:"attempt"`
}

func claim(t *testing.T, api endpoint) jobLease {
	t.Helper()
	lease := decode[jobLease](t, api.request(t, http.MethodPost, jobsPath+"/claim", claimInput(), 200).body)
	if lease.Token == "" || lease.Attempt != 1 {
		t.Fatalf("invalid first lease: %+v", lease)
	}
	return lease
}

func TestResearchJobSuccess(t *testing.T) {
	api := startService(t, serviceConfig{dsn: database(t)})
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	input := researchJob(t, at, 1)
	input["job_id"] = strings.ToUpper(jobID)
	created := api.request(t, http.MethodPost, jobsPath, input, 201)
	if got := created.header.Get("Location"); got != jobPath {
		t.Fatalf("Location = %q, want %q", got, jobPath)
	}
	api.request(t, http.MethodPost, jobsPath, input, 200)
	requireError(t, api.request(t, http.MethodPost, jobsPath, researchJob(t, at, 2), 409), "job_conflict")
}

func claimInput() object { return object{"worker_id": workerID, "claim_id": testID(20)} }

func TestResearchClaimEmptyQueue(t *testing.T) {
	api := startService(t, serviceConfig{dsn: database(t)})
	api.request(t, http.MethodPost, jobsPath+"/claim", claimInput(), http.StatusNoContent)
}

func TestResearchLeaseSuccess(t *testing.T) {
	api := startService(t, serviceConfig{dsn: database(t)})
	api.request(t, http.MethodPost, jobsPath, researchJob(t, time.Now().UTC().Add(-time.Minute), 1), 201)
	lease := claim(t, api)
	if replay := claim(t, api); replay != lease || lease.JobID != jobID {
		t.Fatalf("claim replay = %+v, want lease %+v for %s", replay, lease, jobID)
	}
	heartbeat := object{"worker_id": workerID, "lease_token": lease.Token}
	api.request(t, http.MethodPost, jobPath+"/heartbeat", heartbeat, 200)
}

func TestResearchCallRegistration(t *testing.T) {
	api := startService(t, serviceConfig{dsn: database(t)})
	api.request(t, http.MethodPost, jobsPath, researchJob(t, time.Now().UTC().Add(-time.Minute), 1), 201)
	lease := claim(t, api)
	path := jobPath + "/authorize-call"
	permit := object{"worker_id": workerID, "lease_token": lease.Token, "call_id": testID(21)}
	api.request(t, http.MethodPost, path, permit, http.StatusCreated)
	api.request(t, http.MethodPost, path, permit, http.StatusOK)
	permit["call_id"] = testID(22)
	api.request(t, http.MethodPost, path, permit, http.StatusCreated)
}

func TestPreparedResearchIgnoresHistoricalDailyBudget(t *testing.T) {
	dsn := database(t)
	registry := strings.Repeat("a", 64)
	api := startTradingAPI(t, "TRADINGBOT_DATABASE_URL="+dsn,
		"TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256="+registry)
	cmd := exec.CommandContext(t.Context(), buildCommand(t, "research-budget"),
		"set", "--day", time.Now().UTC().Format(time.DateOnly), "--max-calls", "0")
	cmd.Env = commandEnv("TRADINGBOT_DATABASE_URL=" + dsn)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("record historical research budget: %v: %s", err, output)
	}
	report := decode[object](t, output)
	if report["enforced"] != false || report["status"] != "exhausted" {
		t.Fatalf("unexpected historical research budget report: %+v", report)
	}
	input := researchJob(t, time.Now().UTC().Add(-time.Minute), 1)
	input["job_schema_version"] = "0.3"
	input["analysis_mode"] = "prepared_provider"
	input["identity_registry"] = input["data_manifest"]
	input["security_bindings"] = []object{
		{"symbol": "TSLA", "security_id": "tesla"}, {"symbol": "NVDA", "security_id": "nvidia"},
	}
	api.request(t, http.MethodPost, jobsPath, input, 201)
	claim := claimInput()
	claim["analysis_mode"], claim["identity_registry_sha256"] = "prepared_provider", registry
	lease := decode[jobLease](t, api.request(t, http.MethodPost, jobsPath+"/claim", claim, 200).body)
	permit := object{"worker_id": workerID, "lease_token": lease.Token, "call_id": testID(21)}
	api.request(t, http.MethodPost, jobPath+"/authorize-call", permit, http.StatusCreated)
	permit["call_id"] = testID(22)
	api.request(t, http.MethodPost, jobPath+"/authorize-call", permit, http.StatusCreated)
	job := decode[struct{ Status string }](t, api.request(t, http.MethodGet, jobPath, nil, 200).body)
	if job.Status != "leased" {
		t.Fatalf("job became %q during call registration", job.Status)
	}
}

func TestResearchResult(t *testing.T) {
	dsn := database(t)
	api := startService(t, serviceConfig{dsn: dsn})
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
	api.request(t, http.MethodPost, jobsPath, researchJob(t, at, 1), 201)
	lease := claim(t, api)
	const complete = jobPath + "/complete"
	t.Run("invalid_lease", func(t *testing.T) {
		result := researchResult(t, at, testID(99))
		requireError(t, api.request(t, http.MethodPost, complete, result, 409), "lease_conflict")
	})
	t.Run("invalid_evidence", func(t *testing.T) {
		result := researchResult(t, at, lease.Token)
		result["reports"].(object)["TSLA"].(object)["market_report"] = "corrupted evidence"
		requireError(t, api.request(t, http.MethodPost, complete, result, 422), "invalid_result")
	})
	t.Run("success", func(t *testing.T) {
		result := researchResult(t, at, lease.Token)
		created := api.request(t, http.MethodPost, complete, result, 201)
		const readPath = jobPath + "/result"
		if got := created.header.Get("Location"); got != readPath {
			t.Fatalf("Location = %q, want %q", got, readPath)
		}

		restarted := startService(t, serviceConfig{dsn: dsn})
		for _, reply := range []response{
			restarted.request(t, http.MethodGet, readPath, nil, 200),
			restarted.request(t, http.MethodPost, complete, result, 200),
		} {
			if !bytes.Equal(reply.body, created.body) || bytes.Contains(reply.body, []byte(lease.Token)) {
				t.Fatalf("stored receipt changed or exposed lease token: %s", reply.body)
			}
		}
	})
}

func TestResearchJobInvalidInput(t *testing.T) {
	api := startService(t, serviceConfig{dsn: database(t)})
	at := time.Now().UTC().Add(-time.Minute)
	for _, tc := range []struct {
		name  string
		apply func(object)
		code  string
	}{
		{"invalid_schema", func(j object) { j["job_schema_version"] = "9.9" }, "invalid_job_request"},
		{"invalid_id", func(j object) { j["job_id"] = "not-a-uuid" }, "invalid_job_request"},
		{"invalid_call_limit", func(j object) { j["max_llm_calls"] = 65 }, "invalid_job_request"},
		{"invalid_manifest_url", func(j object) { j["data_manifest"].(object)["ref"] = "https://example.test/data" }, "invalid_job_request"},
		{"stale_snapshot", func(j object) { j["portfolio"].(object)["as_of"] = at.Add(-2 * time.Hour) }, "stale_or_future_snapshot"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := researchJob(t, at, 1)
			tc.apply(input)
			requireError(t, api.request(t, http.MethodPost, jobsPath, input, 422), tc.code)
		})
	}
}

func TestScheduleOccurrence(t *testing.T) {
	api := startService(t, serviceConfig{dsn: database(t)})
	const route = "/v1/research/schedule-occurrences/"
	const schedule = "fixture-calendar"
	at := time.Now().UTC().Truncate(time.Second)
	input := func(when time.Time) object {
		return object{"schema_version": "0.1", "schedule_id": schedule, "scheduled_at": when,
			"max_lateness_seconds": 60, "request_sha256": strings.Repeat("a", 64)}
	}
	path := route + contract.ResearchCalendarJobID(schedule, at.Add(-2*time.Minute))
	t.Run("success", func(t *testing.T) {
		body := input(at.Add(-2 * time.Minute))
		first := api.request(t, http.MethodPost, path, body, 201)
		if !bytes.Contains(first.body, []byte(`"status":"missed"`)) {
			t.Fatalf("receipt = %s, want missed", first.body)
		}
		for _, replay := range []response{
			api.request(t, http.MethodGet, path, nil, 200),
			api.request(t, http.MethodPost, path, body, 200),
		} {
			if !bytes.Equal(first.body, replay.body) {
				t.Fatalf("receipt replay = %s, want %s", replay.body, first.body)
			}
		}
		body["request_sha256"] = strings.Repeat("b", 64)
		requireError(t, api.request(t, http.MethodPost, path, body, 409), "calendar_occurrence_conflict")
	})
	t.Run("open_window", func(t *testing.T) {
		current := route + contract.ResearchCalendarJobID(schedule, at)
		requireError(t, api.request(t, http.MethodPost, current, input(at), 422), "outside_calendar_observation_window")
		requireError(t, api.request(t, http.MethodGet, current, nil, 404), "calendar_occurrence_not_found")
	})
}
