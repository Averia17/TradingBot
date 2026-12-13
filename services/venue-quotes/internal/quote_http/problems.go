package quote_http

import "net/http"

type quoteProblem struct {
	Code     string `json:"code"`
	Category string `json:"category"`
	Detail   string `json:"detail"`
	Action   string `json:"action"`
}

var quoteProblems = map[string]quoteProblem{
	"expected_json":               {"expected_json", "validation", "The quote endpoint expects JSON.", "Send the request with Content-Type: application/json."},
	"request_too_large":           {"request_too_large", "validation", "The quote request exceeds the body size limit.", "Reduce the request size before retrying."},
	"invalid_quote_request":       {"invalid_quote_request", "validation", "The quote request has invalid fields or amounts.", "Check the token mints, amount and slippage fields."},
	"quote_provider_disabled":     {"quote_provider_disabled", "configuration", "The quote provider is disabled.", "Check the configured quote source."},
	"quote_service_busy":          {"quote_service_busy", "dependency", "The quote service is handling its maximum number of requests.", "Retry the quote after current requests finish."},
	"quote_provider_rate_limited": {"quote_provider_rate_limited", "limit", "The provider limited the quote request rate.", "Check provider limits and wait before requesting another quote."},
	"quote_provider_timeout":      {"quote_provider_timeout", "dependency", "The quote provider did not respond before the deadline.", "Check provider availability before requesting another quote."},
	"quote_provider_unavailable":  {"quote_provider_unavailable", "dependency", "The service could not verify a usable quote from the provider.", "Check the quote provider and the adapter logs."},
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, quoteProblems[code])
}
