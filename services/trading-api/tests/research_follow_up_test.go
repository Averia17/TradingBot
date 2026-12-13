package tests

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestResearchFollowUpLeaseDeadline(t *testing.T) {
	registry := strings.Repeat("a", 64)
	api := startTradingAPI(t, "TRADINGBOT_DATABASE_URL="+database(t),
		"TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256="+registry)
	at := time.Now().UTC().Truncate(time.Microsecond)
	deadline := at.Add(15 * time.Second)
	input := researchJob(t, at, 1)
	input["job_schema_version"] = "0.3"
	input["analysis_mode"] = "prepared_provider"
	input["strategy_profile"] = "jupiter_portfolio_v1"
	input["identity_registry"] = input["data_manifest"]
	input["requested_symbols"] = []string{"NVDA"}
	input["security_bindings"] = []object{{"symbol": "NVDA", "security_id": "nvidia"}}
	event := object{"provider": "yahoo-finance", "record_id": "completed-daily-technical", "revision": 1,
		"occurred_at": at.Add(-time.Minute), "ingested_at": at.Add(-time.Second), "price_usd": "101"}
	observation := object{
		"parent_job_id": testID(65), "observed_price_usd": "99", "observed_at": at, "expires_at": deadline,
		"trigger": object{"delay_seconds": 137, "interval_seconds": 23, "max_checks": 73,
			"source": "session_close", "price_operator": "at_or_below", "price_usd": "100"},
		"parent_decision": object{"decision_id": testID(66), "action": "HOLD", "as_of": at.Add(-2 * time.Minute),
			"thesis": "Wait for the close", "invalidation_conditions": []string{"Regular session closes below the threshold"}},
		"archive_event": event,
	}
	input["follow_up_observation"] = observation
	api.request(t, http.MethodPost, jobsPath, input, 422)
	observation["observed_price_usd"], event["price_usd"] = "105", "100"
	api.request(t, http.MethodPost, jobsPath, input, 201)
	api.request(t, http.MethodPost, jobsPath, input, 200)
	claim := claimInput()
	claim["analysis_mode"], claim["identity_registry_sha256"] = "prepared_provider", registry
	lease := decode[struct {
		Deadline  time.Time `json:"attempt_deadline"`
		ExpiresAt time.Time `json:"lease_expires_at"`
	}](t, api.request(t, http.MethodPost, jobsPath+"/claim", claim, 200).body)
	if !lease.Deadline.Equal(deadline) || !lease.ExpiresAt.Equal(deadline) {
		t.Fatalf("follow-up lease extends beyond its hourly deadline: %+v", lease)
	}
}
