package tests

import (
	"bytes"
	"encoding/json"
	"net/http"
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

func TestPreparedResearchStrategyProfile(t *testing.T) {
	request := researchJob(t, time.Now().UTC(), 1)
	request["job_schema_version"] = "0.3"
	request["analysis_mode"] = "prepared_provider"
	request["identity_registry"] = request["data_manifest"]
	request["security_bindings"] = []object{
		{"symbol": "TSLA", "security_id": "tesla"}, {"symbol": "NVDA", "security_id": "nvidia"},
	}
	for _, profile := range []string{"swing_3d_v1", "swing_3d_early_entry_v1", "unknown"} {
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

func TestResearchCallBudgetExhausted(t *testing.T) {
	api := startService(t, serviceConfig{dsn: database(t)})
	api.request(t, http.MethodPost, jobsPath, researchJob(t, time.Now().UTC().Add(-time.Minute), 1), 201)
	lease := claim(t, api)
	path := jobPath + "/authorize-call"
	permit := object{"worker_id": workerID, "lease_token": lease.Token, "call_id": testID(21)}
	api.request(t, http.MethodPost, path, permit, http.StatusCreated)
	api.request(t, http.MethodPost, path, permit, http.StatusOK)
	permit["call_id"] = testID(22)
	requireError(t, api.request(t, http.MethodPost, path, permit, 422), "budget_exhausted")
}

func TestResearchCallBudgetOperationalAlert(t *testing.T) {
	dsn := database(t)
	token := strings.Repeat("a", 64)
	deliveries := make(chan map[string]string, 2)
	outbox := startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/operations/alerts" ||
			r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("invalid operations outbox request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var event map[string]string
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		deliveries <- event
		w.WriteHeader(http.StatusAccepted)
	}), "")
	api := startTradingAPI(t, "TRADINGBOT_DATABASE_URL="+dsn,
		"TRADINGBOT_ALERT_URL="+outbox.url+"/v1/operations/alerts", "TRADINGBOT_ALERT_TOKEN="+token)
	api.request(t, http.MethodPost, jobsPath, researchJob(t, time.Now().UTC().Add(-time.Minute), 1), 201)
	lease := claim(t, api)
	path := jobPath + "/authorize-call"
	permit := object{"worker_id": workerID, "lease_token": lease.Token, "call_id": testID(21)}
	api.request(t, http.MethodPost, path, permit, http.StatusCreated)
	permit["call_id"] = testID(22)
	requireError(t, api.request(t, http.MethodPost, path, permit, 422), "budget_exhausted")
	select {
	case event := <-deliveries:
		if event["schema_version"] != "1" || event["code"] != "budget_exhausted" ||
			event["source"] != "trading-api" || event["reference"] != jobID || len(event) != 4 {
			t.Fatalf("unexpected operational alert %+v", event)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Trading API did not report exhausted budget")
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
