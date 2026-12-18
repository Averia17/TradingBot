package tests

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestPreparedResearchAttemptFailure(t *testing.T) {
	tests := []struct {
		name       string
		source     string
		code       string
		snapshotAt func() time.Time
	}{
		{"provider_bad_request", "research-worker", "provider_bad_request", func() time.Time { return time.Now().UTC() }},
		{"provider_schema_rejected", "research-worker", "provider_bad_request_invalid_json_schema", func() time.Time { return time.Now().UTC() }},
		{"expired_lease", "trading-api", "research_lease_expired", func() time.Time { return time.Now().UTC().Add(-time.Hour + 4*time.Second) }},
		{"retryable_provider_error", "research-worker", "provider_network_error", func() time.Time { return time.Now().UTC() }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dsn := database(t)
			registry := strings.Repeat("a", 64)
			alerts := make(chan map[string]string, 8)
			var transmissions atomic.Int32
			outbox := startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var event map[string]string
				if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
					t.Errorf("decode operations event: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				alerts <- event
				// Simulate an outbox outage followed by recovery.
				if transmissions.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.WriteHeader(http.StatusAccepted)
			}), "")
			api := startTradingAPI(t, "TRADINGBOT_DATABASE_URL="+dsn,
				"TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256="+registry,
				"TRADINGBOT_ALERT_URL="+outbox.url+"/v1/operations/alerts",
				"TRADINGBOT_ALERT_TOKEN="+strings.Repeat("a", 32))
			snapshotAt := tc.snapshotAt().Truncate(time.Microsecond)
			input := researchJob(t, snapshotAt, 1)
			input["job_schema_version"] = "0.3"
			input["analysis_mode"] = "prepared_provider"
			input["identity_registry"] = input["data_manifest"]
			input["security_bindings"] = []object{
				{"symbol": "TSLA", "security_id": "tesla"}, {"symbol": "NVDA", "security_id": "nvidia"},
			}
			api.request(t, http.MethodPost, jobsPath, input, http.StatusCreated)
			claim := claimInput()
			claim["analysis_mode"], claim["identity_registry_sha256"] = "prepared_provider", registry
			claim["attempt_reporting"] = "v1"
			lease := decode[jobLease](t, api.request(t, http.MethodPost, jobsPath+"/claim", claim, http.StatusOK).body)
			if tc.code != "research_lease_expired" {
				failure := object{"worker_id": workerID, "lease_token": lease.Token, "code": tc.code}
				api.request(t, http.MethodPost, jobPath+"/fail-attempt", failure, http.StatusNoContent)
				api.request(t, http.MethodPost, jobPath+"/fail-attempt", failure, http.StatusNoContent)
				failure["code"] = "provider_rate_limit"
				requireError(t, api.request(t, http.MethodPost, jobPath+"/fail-attempt", failure, http.StatusConflict),
					"attempt_report_conflict")
			}
			claim["claim_id"] = testID(21)
			if strings.HasPrefix(tc.code, "provider_bad_request") {
				api.request(t, http.MethodPost, jobsPath+"/claim", claim, http.StatusNoContent)
				if got := decode[struct{ Status string }](t, api.request(t, http.MethodGet, jobPath, nil, http.StatusOK).body).Status; got != "failed" {
					t.Fatalf("status = %q, want failed", got)
				}
			}
			if tc.code == "provider_network_error" {
				api.request(t, http.MethodPost, jobsPath+"/claim", claim, http.StatusNoContent)
				deadline := time.Now().Add(time.Minute + 5*time.Second)
				for {
					response, err := api.do(t.Context(), http.MethodPost, jobsPath+"/claim", "application/json", encode(t, claim))
					if err != nil {
						t.Fatal(err)
					}
					if response.status == http.StatusOK {
						if next := decode[jobLease](t, response.body); next.Attempt != 2 || next.Token == lease.Token {
							t.Fatalf("invalid replacement lease: attempt %d", next.Attempt)
						}
						break
					}
					if response.status != http.StatusNoContent || time.Now().After(deadline) {
						t.Fatalf("replacement claim: HTTP %d: %s", response.status, response.body)
					}
					time.Sleep(500 * time.Millisecond)
				}
			}
			for range 2 {
				select {
				case event := <-alerts:
					if event["source"] != tc.source || event["code"] != tc.code || event["reference"] != jobID+":1" {
						t.Fatalf("unexpected operations event: %+v", event)
					}
				case <-time.After(12 * time.Second):
					t.Fatal("attempt alert was not delivered")
				}
			}
		})
	}
}
