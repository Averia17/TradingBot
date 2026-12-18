package trading_api

import "net/http"

// Only approved public descriptions belong in this response.
type problem struct {
	Code     string `json:"error"`
	Category string `json:"category"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail"`
	Action   string `json:"action"`
}

type problemDescription struct {
	detail   string
	action   string
	category string
	notify   bool
}

var problems = map[string]problemDescription{
	"unsupported_content_type":               {detail: "This endpoint accepts JSON.", action: "Send the request with Content-Type: application/json."},
	"body_too_large":                         {detail: "The request exceeds this endpoint's body size limit.", action: "Reduce the request size before submitting it."},
	"invalid_job_id":                         {detail: "The job identifier is not a valid UUID.", action: "Use the job ID returned when the request was accepted."},
	"invalid_requested_symbols":              {detail: "The requested symbols are missing or invalid.", action: "Supply a nonempty list of unique supported symbols."},
	"invalid_job_request":                    {detail: "The job does not satisfy the research request contract.", action: "Check the schema version, symbol bindings and model call settings."},
	"invalid_portfolio":                      {detail: "The portfolio snapshot is invalid.", action: "Check the snapshot ID, timestamp, positions and decimal amounts."},
	"invalid_batch":                          {detail: "The decisions do not satisfy the research contract or freshness window.", action: "Check the batch version, evidence, timestamps and decimal amounts."},
	"invalid_allocation":                     {detail: "The decisions do not fit the submitted portfolio and symbol set.", action: "Recalculate allocation against this snapshot and check available cash and positions."},
	"stale_or_future_snapshot":               {detail: "The research snapshot falls outside the accepted time window.", action: "Capture a current portfolio snapshot and check the source clock.", category: "precondition"},
	"research_identity_registry_unavailable": {detail: "This deployment does not have a registry configured for identity-bound research.", action: "Configure the approved registry before submitting this job.", category: "configuration"},
	"research_identity_registry_mismatch":    {detail: "The job was prepared with a different identity registry.", action: "Rebuild it with the registry approved by this deployment.", category: "precondition"},
	"identity_registry_mismatch":             {detail: "The worker and Trading API use different identity registry hashes.", action: "Configure both services with the same approved registry.", category: "configuration"},
	"job_conflict":                           {detail: "The job or snapshot ID is already bound to different content.", action: "Read the existing job and use a new ID only for a new job."},
	"job_not_found":                          {detail: "Trading API has no job with that ID.", action: "Use the accepted job ID and check the Trading API environment."},
	"lease_conflict":                         {detail: "This worker no longer holds the active lease for the job.", action: "Stop this attempt and let the queue assign an active lease.", notify: true},
	"attempt_report_conflict":                {detail: "This attempt is no longer active or already has a different failure report.", action: "Read the job status. Replays require the original lease and failure code."},
	"call_conflict":                          {detail: "This call conflicts with a previously recorded permit or usage receipt.", action: "Check the call ID and attempt. Replay requires the original payload.", notify: true},
	"call_permit_not_found":                  {detail: "There is no durable permit for this model call.", action: "Check that the call was authorized against this job before recording usage."},
	"invalid_call_usage":                     {detail: "The usage receipt is invalid or does not match the authorized call.", action: "Check the call ID and usage contract."},
	"result_not_found":                       {detail: "Trading API has no saved result for this job.", action: "Read the job status to see whether it is still running or has ended."},
	"result_conflict":                        {detail: "A different result is already saved for this job.", action: "Read the saved result before attempting further processing."},
	"invalid_result":                         {detail: "The submitted result does not satisfy the job's research contract.", action: "Check the result schema, portfolio snapshot, evidence and call usage."},
	"paper_insufficient_funds":               {detail: "The PAPER account has insufficient available cash or position quantity for this reservation.", action: "Read the current account and reservations before changing the order size.", category: "limit", notify: true},
	"paper_insufficient_cash":                {detail: "Available PAPER cash cannot cover the BUY reservation and its fees.", action: "Check free cash and existing reservations before changing the order size.", category: "limit", notify: true},
	"paper_insufficient_quantity":            {detail: "The available PAPER position cannot cover the SELL reservation.", action: "Check the held quantity and open SELL reservations.", category: "limit", notify: true},
	"paper_snapshot_stale":                   {detail: "The PAPER account changed after this order's snapshot.", action: "Read the current account and recompute the order.", category: "precondition", notify: true},
	"paper_quote_expired":                    {detail: "The PAPER quote expired before reservation.", action: "Obtain a fresh quote and recheck the order.", category: "precondition", notify: true},
	"paper_conflict":                         {detail: "The PAPER order conflicts with its existing state or recorded request.", action: "Read the order and verify the original request before retrying.", notify: true},
	"paper_record_not_found":                 {detail: "The requested PAPER account, order or observation was not found.", action: "Check the account and order IDs or the requested observation time."},
	"invalid_paper_request":                  {detail: "The PAPER request has invalid fields or conflicting identifiers.", action: "Check account and order IDs, timestamp formats and the scale of decimal amounts."},
	"paper_storage_unavailable":              {detail: "Trading API could not confirm the PAPER account operation.", action: "Check Accounts and its datastore. Read the account or order state before retrying a write."},
	"storage_unavailable":                    {detail: "Trading API could not confirm the operation in research storage.", action: "Check Trading API and its datastore. Use the original request ID to check or replay an idempotent write."},
	"watchlist_full":                         {detail: "The watchlist and open PAPER positions have reached the research target limit.", action: "Review the watchlist and remove an unneeded symbol before adding another.", category: "limit"},
	"security_unavailable":                   {detail: "The ticker has no unambiguous supported identity with the required archive data.", action: "Choose an entry from the available securities list.", category: "precondition"},
	"watchlist_unavailable":                  {detail: "Trading API could not confirm the watchlist operation.", action: "Check Trading API, Accounts and the research archive. Read the watchlist before repeating a change."},
	"watchlist_refresh_pending":              {detail: "A research job for an earlier watchlist revision is still active.", action: "Wait for that job to finish before starting a new analysis.", category: "precondition"},
	"refresh_conflict":                       {detail: "The refresh conflicts with the current watchlist revision or the request ID's existing binding.", action: "Read the current watchlist and verify whether the original request was already accepted."},
	"refresh_job_not_found":                  {detail: "There is no analysis with this ID for the configured portfolio.", action: "Use the job ID returned by the portfolio refresh request."},
	"research_input_unavailable":             {detail: "Trading API could not admit the job using a current account and market snapshot.", action: "Check Accounts and the market archive publisher, then start a fresh analysis.", category: "dependency"},
	"research_no_targets":                    {detail: "The watchlist is empty and the PAPER account has no positions.", action: "Add a supported security to the watchlist before starting analysis.", category: "precondition"},
	"research_account_unavailable":           {detail: "Trading API could not verify the current PAPER account state.", action: "Check Accounts and its datastore before starting analysis.", category: "dependency"},
	"research_market_unavailable":            {detail: "Trading API could not verify current archived market data for the portfolio.", action: "Check the market archive publisher and coverage of the selected securities.", category: "dependency"},
	"research_admission_stale":               {detail: "The account snapshot fell outside the admission window before the job was saved.", action: "Start a new analysis using a fresh snapshot.", category: "precondition"},
	"report_unavailable":                     {detail: "Trading API could not reconstruct the requested research report.", action: "Check the saved result and report archive for this job."},
	"research_result_expired":                {detail: "The result expired before Trading API could save it.", action: "Start a new analysis with fresh inputs.", category: "precondition", notify: true},
	"research_result_usage_mismatch":         {detail: "The result's reported model usage does not match its durable call permits.", action: "Compare the worker usage receipts and result provenance for this attempt.", category: "precondition", notify: true},
}

var defaultProblems = map[string]problemDescription{
	"validation": {detail: "The request does not match this endpoint's input requirements.", action: "Check the endpoint, request fields and documented formats."},
	"access":     {detail: "The request is not authorized for this operation.", action: "Check the configured credentials and permissions."},
	"not_found":  {detail: "The requested resource was not found.", action: "Check the identifier and environment."},
	"conflict":   {detail: "The request conflicts with the current resource state.", action: "Read the current state before retrying."},
	"dependency": {detail: "A dependency could not complete the operation.", action: "Check service health and verify the operation's state before retrying."},
	"server":     {detail: "Trading API could not complete the operation.", action: "Check Trading API health and logs for this operation."},
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeProblem(w, status, code, "")
}

func writeProblem(w http.ResponseWriter, status int, code, reason string) {
	key := code
	if reason != "" {
		key = reason
	}
	description := problems[key]
	category := description.category
	if category == "" {
		category = httpProblemCategory(status)
	}
	if description.detail == "" {
		description = defaultProblems[category]
	}
	if response, ok := w.(*operationResponse); ok && (status >= 500 || description.notify) {
		response.code = key
	}
	writeJSON(w, status, problem{code, category, reason, description.detail, description.action})
}

func httpProblemCategory(status int) string {
	switch status {
	case http.StatusUnauthorized, http.StatusForbidden:
		return "access"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return "dependency"
	}
	if status >= 500 {
		return "server"
	}
	return "validation"
}
