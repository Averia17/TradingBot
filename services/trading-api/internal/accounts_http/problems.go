package accounts_http

import "net/http"

type accountProblem struct {
	Code     string `json:"error"`
	Category string `json:"category"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail"`
	Action   string `json:"action"`
}

var accountProblems = map[string]accountProblem{
	"invalid_paper_request":       {"invalid_paper_request", "validation", "", "Accounts rejected the request format or values.", "Check the account and order identifiers and the contract for decimal amounts."},
	"body_too_large":              {"body_too_large", "validation", "", "The Accounts request exceeds the maximum body size.", "Reduce the request size before submitting it."},
	"unsupported_content_type":    {"unsupported_content_type", "validation", "", "The Accounts operation expects JSON.", "Send the request with Content-Type: application/json."},
	"paper_internal_disabled":     {"paper_internal_disabled", "configuration", "", "The internal Accounts API is disabled.", "Check whether this deployment exposes the Accounts operation."},
	"paper_internal_unauthorized": {"paper_internal_unauthorized", "access", "", "Accounts rejected the service credentials.", "Check the configured Accounts client token."},
	"paper_record_not_found":      {"paper_record_not_found", "not_found", "", "Accounts has no record for the requested identifier.", "Check the account, order or job identifier."},
	"paper_snapshot_stale":        {"paper_snapshot_stale", "precondition", "", "The account version changed before the operation was applied.", "Read the current account snapshot and recompute the operation."},
	"paper_quote_expired":         {"paper_quote_expired", "precondition", "", "The supplied PAPER quote expired.", "Obtain a fresh quote and recheck the operation."},
	"paper_conflict":              {"paper_conflict", "conflict", "", "The request conflicts with an existing Accounts record.", "Read the record and compare the original request."},
	"paper_insufficient_funds":    {"paper_insufficient_funds", "limit", "", "Accounts could not reserve the requested cash or quantity.", "Check the available balance, positions and reservations."},
	"paper_insufficient_cash":     {"paper_insufficient_funds", "limit", "paper_insufficient_cash", "Available cash is below the required BUY reserve, including fees.", "Check free cash and existing reservations."},
	"paper_insufficient_quantity": {"paper_insufficient_funds", "limit", "paper_insufficient_quantity", "Available quantity is below the required SELL reserve.", "Check the holding and its open reservations."},
	"paper_api_busy":              {"paper_api_busy", "dependency", "", "Accounts is processing its maximum number of concurrent requests.", "Check the state of the original request before retrying."},
	"paper_storage_unavailable":   {"paper_storage_unavailable", "dependency", "", "Accounts could not confirm the requested operation in storage.", "Check Accounts and PostgreSQL. Read the operation state before retrying a write."},
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, accountProblems[code])
}
