package tests

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestPreparedResearchAttemptDeadline(t *testing.T) {
	for _, tc := range []struct {
		name        string
		snapshotAge time.Duration
	}{
		{"fresh_snapshot", time.Minute},
		{"freshness_cutoff", 40 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := strings.Repeat("a", 64)
			api := startTradingAPI(t, "TRADINGBOT_DATABASE_URL="+database(t),
				"TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256="+registry)
			snapshotAt := time.Now().UTC().Truncate(time.Microsecond).Add(-tc.snapshotAge)
			input := researchJob(t, snapshotAt, 1)
			input["job_schema_version"] = "0.3"
			input["analysis_mode"] = "prepared_provider"
			input["identity_registry"] = input["data_manifest"]
			input["security_bindings"] = []object{
				{"symbol": "TSLA", "security_id": "tesla"}, {"symbol": "NVDA", "security_id": "nvidia"},
			}
			api.request(t, http.MethodPost, jobsPath, input, http.StatusCreated)
			request := claimInput()
			request["analysis_mode"], request["identity_registry_sha256"] = "prepared_provider", registry
			type leaseTimes struct {
				Token    string    `json:"lease_token"`
				Expires  time.Time `json:"lease_expires_at"`
				Deadline time.Time `json:"attempt_deadline"`
			}
			lease := decode[leaseTimes](t, api.request(t, http.MethodPost, jobsPath+"/claim", request, http.StatusOK).body)
			want := lease.Expires.Add(29 * time.Minute)
			if cutoff := snapshotAt.Add(time.Hour); cutoff.Before(want) {
				want = cutoff
			}
			if !lease.Deadline.Equal(want) {
				t.Fatalf("attempt deadline = %s, want %s", lease.Deadline, want)
			}
			heartbeat := object{"worker_id": workerID, "lease_token": lease.Token}
			renewed := decode[leaseTimes](t, api.request(t, http.MethodPost, jobPath+"/heartbeat", heartbeat, http.StatusOK).body)
			if !renewed.Deadline.Equal(want) {
				t.Fatalf("heartbeat changed attempt deadline to %s, want %s", renewed.Deadline, want)
			}
		})
	}
}
