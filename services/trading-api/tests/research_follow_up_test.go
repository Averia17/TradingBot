package tests

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestResearchAcceptsModelHoldRankingAndIntradayPlan(t *testing.T) {
	registry := strings.Repeat("a", 64)
	api := startTradingAPI(t, "TRADINGBOT_DATABASE_URL="+database(t),
		"TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256="+registry)
	input := researchJob(t, time.Now().UTC().Truncate(time.Microsecond), 1)
	input["job_schema_version"] = "0.3"
	input["analysis_mode"] = "prepared_provider"
	input["strategy_profile"] = "jupiter_portfolio_v1"
	input["identity_registry"] = input["data_manifest"]
	input["security_bindings"] = []object{
		{"symbol": "TSLA", "security_id": "tesla"}, {"symbol": "NVDA", "security_id": "nvidia"},
	}
	api.request(t, http.MethodPost, jobsPath, input, 201)
	claim := claimInput()
	claim["analysis_mode"], claim["identity_registry_sha256"] = "prepared_provider", registry
	lease := decode[claimedRefresh](t, api.request(t, http.MethodPost, jobsPath+"/claim", claim, 200).body)
	completePortfolioRefresh(t, api, lease.jobLease, lease.Request, func(string) {}, func(result object) {
		delete(result["metadata"].(object), "portfolio_trade_risk")
		for i, raw := range result["batch"].(object)["intents"].([]any) {
			intent := raw.(object)
			intent["action"], intent["notional_usd"] = "HOLD", "0"
			intent["horizon"] = object{"min_hours": 1, "max_hours": 12}
			intent["hold_watch"] = object{"rank": i + 1, "confirmation": "Review the model's condition",
				"expires_after_seconds": 600}
			delete(intent, "follow_up")
			if i == 0 {
				intent["follow_up"] = object{"source": "intraday_breakout", "delay_seconds": 5,
					"interval_seconds": 60, "max_checks": 3, "price_operator": nil, "price_usd": nil}
			}
		}
	})
	reply := api.request(t, http.MethodGet, jobsPath+"/"+lease.JobID+"/result", nil, http.StatusOK)
	if !strings.Contains(string(reply.body), `"hold_watch"`) || !strings.Contains(string(reply.body), `"intraday_breakout"`) {
		t.Fatalf("durable result lost the model's ranking or trigger: %s", reply.body)
	}
}

func TestResearchFollowUpLeaseDeadline(t *testing.T) {
	for _, source := range []string{"session_close", "intraday_breakout"} {
		t.Run(source, func(t *testing.T) { testResearchFollowUpLeaseDeadline(t, source) })
	}
}

func testResearchFollowUpLeaseDeadline(t *testing.T, source string) {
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
	if source == "intraday_breakout" {
		observation["trigger"] = object{"delay_seconds": 5, "interval_seconds": 60, "max_checks": 60,
			"source": "intraday_breakout", "price_operator": nil, "price_usd": nil}
		event["occurred_at"] = at.Add(-time.Minute).Truncate(time.Minute)
		api.request(t, http.MethodPost, jobsPath, input, 422)
		event["record_id"] = "intraday-breakout"
	} else {
		api.request(t, http.MethodPost, jobsPath, input, 422)
	}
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
