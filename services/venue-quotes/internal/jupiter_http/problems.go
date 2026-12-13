package jupiter_http

import "net/http"

type jupiterProblem struct {
	Code     string `json:"code"`
	Category string `json:"category"`
	Detail   string `json:"detail"`
	Action   string `json:"action"`
}

type jupiterProblemText struct {
	category string
	detail   string
	action   string
}

var jupiterProblems = map[string]jupiterProblemText{
	"adapter_busy":                      {"dependency", "The Jupiter adapter has reached its concurrent request limit.", "Check the state of the original request before retrying."},
	"invalid_price_request":             {"validation", "The price request has invalid token identifiers or parameters.", "Check the mint addresses and price request contract."},
	"invalid_balance_request":           {"validation", "The balance request has invalid wallet or token inputs.", "Check the wallet address, mint addresses and balance query parameters."},
	"invalid_swap_request":              {"validation", "The swap request has invalid fields or amount encoding.", "Check the token mints, raw integer amounts and required request fields."},
	invalidExecutionCode:                {"validation", "The submitted execution request failed input validation.", "Check the attempt ID and the execution payload contract."},
	invalidStatusCode:                   {"validation", "The requested transaction cannot be identified.", "Check the signature and transaction status request contract."},
	"price_provider_disabled":           {"configuration", "The Jupiter price provider is disabled.", "Check the adapter's configured price source."},
	"balance_not_configured":            {"configuration", "No balance source is set up for this adapter.", "Check the configured Solana balance source."},
	"swap_preparation_disabled":         {"configuration", "Swap preparation is disabled on this adapter.", "Check whether this deployment exposes the preparation endpoint."},
	"swap_execution_disabled":           {"configuration", "Swap execution is disabled on this adapter.", "Check the owner-approved execution configuration."},
	"transaction_status_not_configured": {"configuration", "This adapter has no transaction status source configured.", "Check the configured Solana transaction status source."},
	"executor_authentication_required":  {"access", "The executor credentials were rejected.", "Check the configured executor token."},
	"expected_json":                     {"validation", "This endpoint expects a JSON request.", "Send the request with Content-Type: application/json."},
	"request_too_large":                 {"validation", "The request exceeds the Jupiter adapter's body size limit.", "Reduce the request size before submitting it."},
	"minimum_output_not_met":            {"limit", "The Jupiter quote would return less than the requested minimum output.", "Review a fresh quote and the minimum received amount before continuing."},
	"provider_rate_limited":             {"limit", "The Jupiter dependency limited the request rate.", "Check the provider's limit and wait before another request."},
	"provider_timeout":                  {"dependency", "The provider did not respond before the deadline.", "Check the status of the original operation before retrying a submission."},
	"provider_unavailable":              {"dependency", "The adapter could not verify a usable provider response.", "Check Jupiter or Solana availability and the adapter logs."},
	"swap_approval_rejected":            {"precondition", "The swap did not match the recorded approval.", "Compare the approved operation with the submitted request."},
	"swap_approval_expired":             {"precondition", "The recorded approval expired before execution.", "Read the existing attempt before preparing a new operation."},
	"swap_attempt_conflict":             {"conflict", "This request conflicts with an existing swap attempt.", "Read the original attempt and compare its recorded operation."},
	"swap_attempt_not_found":            {"not_found", "There is no swap attempt with that ID.", "Check the attempt ID and execution environment."},
	"swap_settlement_pending":           {"precondition", "The original swap has no confirmed final settlement.", "Continue checking the original transaction before any repeat submission."},
	"swap_settlement_mismatch":          {"precondition", "The observed settlement differs from the recorded swap.", "Compare the original operation with the confirmed transaction."},
	"swap_settlement_failed":            {"precondition", "The transaction status confirms that settlement failed.", "Inspect the recorded transaction and reservation state."},
	"swap_settlement_unverifiable":      {"dependency", "The adapter could not verify settlement evidence.", "Check the original transaction and repeat reconciliation when evidence is available."},
	"swap_execution_unavailable":        {"server", "The adapter cannot confirm the execution operation.", "Check the original attempt and adapter logs before taking further action."},
}

func writeError(w http.ResponseWriter, status int, code string) {
	description := jupiterProblems[code]
	if code == "swap_execution_unavailable" && status == http.StatusServiceUnavailable {
		description.category = "dependency"
	}
	writeJSON(w, status, jupiterProblem{code, description.category, description.detail, description.action})
}
