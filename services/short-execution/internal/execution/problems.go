package execution

import "net/http"

type shortProblem struct {
	Code     string `json:"error"`
	Category string `json:"category"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail"`
	Action   string `json:"action"`
}

type shortProblemText struct {
	category string
	detail   string
	action   string
}

var shortProblems = map[string]shortProblemText{
	"shorts_disabled":                  {"configuration", "Live short execution is disabled in this deployment.", "Check the owner-approved short execution configuration."},
	"unauthorized":                     {"access", "Short Execution rejected the API credentials.", "Check the configured service token."},
	"invalid_live_short_intent":        {"validation", "The short intent is invalid or has expired.", "Check the intent contract, configured venue and expiration."},
	"intent_conflict":                  {"conflict", "This intent conflicts with a journal record or active operation.", "Read the journal entry for this intent before any further action."},
	"intent_not_found":                 {"not_found", "No journal entry is available for this intent.", "Check the intent ID and execution environment."},
	"intent_expired":                   {"precondition", "The intent expired before this operation.", "Read the journal entry and verify its current state."},
	"invalid_intent_state":             {"validation", "The requested intent action or identifier is invalid.", "Check the intent ID and the endpoint contract."},
	"venue_preparation_refused":        {"precondition", "Short Execution could not prepare the order.", "Check the instrument policy and Hyperliquid connectivity."},
	"venue_preflight_refused":          {"precondition", "The order did not pass the final check before submission.", "Check the original intent and current venue conditions."},
	"execution_fee_limit":              {"limit", "Hyperliquid's estimated fee exceeds the configured policy limit.", "Compare the estimated fee with the current owner policy."},
	"collateral_limit":                 {"limit", "The short requires more collateral than is currently available or allowed.", "Check available collateral and the configured maximum."},
	"minimum_notional":                 {"limit", "The order size is below the venue's minimum notional.", "Compare the intent's notional with the venue minimum."},
	"venue_delegation_inactive":        {"configuration", "Hyperliquid did not confirm an active API wallet grant.", "Check the configured wallet grant and venue delegation."},
	"venue_timeout":                    {"dependency", "Hyperliquid checks did not return before the deadline.", "Check venue availability and the current journal state."},
	"invalid_venue_preparation":        {"dependency", "The prepared payload failed verification for this intent.", "Check the adapter output and journal by intent ID."},
	"invalid_signed_transaction":       {"validation", "The submitted signed payload could not be decoded.", "Check the signed transaction format."},
	"signed_message_mismatch":          {"precondition", "The signed payload differs from the prepared message in the journal.", "Inspect the existing intent and the signed payload before continuing."},
	"prepared_message_unavailable":     {"server", "Short Execution could not read the prepared message.", "Inspect the journal record before further action."},
	"venue_reconciliation_unavailable": {"dependency", "Hyperliquid did not confirm the status of the submitted order.", "Check the venue and reconcile the existing intent before retrying."},
	"invalid_venue_evidence":           {"dependency", "The venue evidence failed reconciliation checks.", "Inspect the venue evidence for this journal entry."},
	"journal_unavailable":              {"dependency", "Short Execution could not confirm the operation in the journal.", "Check the journal database and the existing intent before retrying."},
}

func fail(w http.ResponseWriter, status int, code string) {
	writeShortProblem(w, status, code, "")
}

func writeShortProblem(w http.ResponseWriter, status int, code, reason string) {
	description := shortProblems[code]
	if reason != "" {
		description = shortProblems[reason]
	}
	writeJSON(w, status, shortProblem{code, description.category, reason, description.detail, description.action})
}
