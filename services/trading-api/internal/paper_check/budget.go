package paper_check

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/trading-api/internal/jobs"
	"tradingbot/trading-api/internal/trading_api"
)

type researchBudget struct {
	JobID                 string `json:"job_id"`
	Status                string `json:"job_status,omitempty"`
	Limit                 *int   `json:"max_llm_calls,omitempty"`
	DurablePermits        int    `json:"durable_permits"`
	UnconfirmedPermits    int    `json:"unconfirmed_permits"`
	LegacyBudgetUnknown   bool   `json:"legacy_budget_unknown"`
	CompletedAttempt      *int   `json:"completed_attempt,omitempty"`
	ReportedCalls         *int   `json:"reported_llm_calls,omitempty"`
	MissingTokenCallUsage *int   `json:"missing_token_call_usage,omitempty"`
}

func checkBudget(ctx context.Context, tx pgx.Tx, r *report) error {
	b := r.Research
	archivedJob := jobs.Job{ID: b.JobID}
	archivedResult := jobs.Result{JobID: b.JobID}
	var requestHash, completionHash []byte
	var completedAt *time.Time
	var registrySHA string
	var attemptsMatchRegistry bool
	var currentAttempt, completionPermits int
	err := tx.QueryRow(ctx, `SELECT j.status, j.attempt_count, j.legacy_budget_unknown, j.request, j.request_sha256,
		j.created_at, j.identity_registry_sha256,
		NOT EXISTS(SELECT 1 FROM research_job_attempts a WHERE a.job_id=j.id AND a.identity_registry_sha256<>j.identity_registry_sha256),
		r.payload, r.payload_sha256, r.attempt, r.completed_at, permits.total, permits.completed
		FROM research_jobs j LEFT JOIN research_job_results r ON r.job_id=j.id
		CROSS JOIN LATERAL (
			SELECT count(*)::integer AS total,
				count(*) FILTER (WHERE p.attempt=r.attempt)::integer AS completed
			FROM research_call_permits p WHERE p.job_id=j.id
		) permits WHERE j.id=$1`, b.JobID).Scan(&b.Status, &currentAttempt, &b.LegacyBudgetUnknown, &archivedJob.Request, &requestHash,
		&archivedJob.CreatedAt, &registrySHA, &attemptsMatchRegistry, &archivedResult.Payload, &completionHash,
		&b.CompletedAttempt, &completedAt, &b.DurablePermits, &completionPermits)
	if errors.Is(err, pgx.ErrNoRows) {
		r.add("research_job_not_found")
		return nil
	}
	if err != nil {
		return err
	}
	if b.LegacyBudgetUnknown {
		r.add("research_budget_legacy_unknown")
	}
	var input struct {
		Version  string          `json:"job_schema_version"`
		ID       string          `json:"job_id"`
		Limit    *int            `json:"max_llm_calls"`
		Registry json.RawMessage `json:"identity_registry"`
	}
	parsed := json.Unmarshal(archivedJob.Request, &input) == nil
	bound := input.Version == "0.2" || input.Version == "0.3" || registrySHA != ""
	validBinding := input.Version == "0.1" && len(input.Registry) == 0
	if bound {
		validBinding = trading_api.CheckArchivedIdentityRequest(archivedJob, registrySHA)
	}
	if !parsed || !matchesDigest(archivedJob.Request, requestHash) || !validBinding || !attemptsMatchRegistry ||
		input.ID != b.JobID || input.Version != "0.3" && (input.Limit == nil || *input.Limit < 1 || *input.Limit > 64) {
		r.add("research_budget_invalid")
	} else {
		b.Limit = input.Limit
	}

	b.UnconfirmedPermits = b.DurablePermits
	if (b.Status == "completed") != (b.CompletedAttempt != nil) ||
		(b.CompletedAttempt != nil && (*b.CompletedAttempt != currentAttempt || completedAt == nil)) {
		r.add("research_result_state_mismatch")
	} else if b.CompletedAttempt != nil {
		archivedJob.Status = b.Status
		archivedResult.Attempt, archivedResult.CompletedAt = *b.CompletedAttempt, *completedAt
		checkReportedUsage(r, archivedJob, archivedResult, completionHash, completionPermits, bound)
	}
	if b.UnconfirmedPermits > 0 {
		r.add("research_permit_usage_unconfirmed")
	}
	return nil
}

func checkReportedUsage(r *report, job jobs.Job, receipt jobs.Result, hash []byte, permits int, bound bool) {
	var result struct {
		Version  string `json:"result_schema_version"`
		Metadata struct {
			Calls        *int `json:"llm_calls"`
			MissingUsage *int `json:"missing_usage_calls"`
		} `json:"metadata"`
	}
	if !matchesDigest(receipt.Payload, hash) || json.Unmarshal(receipt.Payload, &result) != nil ||
		bound != (result.Version == "0.3" || result.Version == "0.4") ||
		bound && trading_api.ValidateArchivedResearchResult(job, receipt) != nil {
		r.add("research_result_integrity_failed")
		return
	}
	usage := result.Metadata
	workerResult := result.Version == "0.2" || result.Version == "0.3" || result.Version == "0.4"
	if (result.Version != "0.1" && !workerResult) || usage.Calls == nil || *usage.Calls < 0 || *usage.Calls > 64 ||
		(result.Version == "0.1" && *usage.Calls != 0) ||
		(workerResult && (*usage.Calls == 0 || usage.MissingUsage == nil || *usage.MissingUsage < 0 || *usage.MissingUsage > *usage.Calls)) {
		r.add("research_usage_unknown")
		return
	}
	b := r.Research
	b.ReportedCalls = usage.Calls
	if workerResult {
		b.MissingTokenCallUsage = usage.MissingUsage
		if *usage.MissingUsage > 0 {
			r.add("research_token_usage_missing")
		}
	}
	if *usage.Calls != permits {
		r.add("research_usage_mismatch")
		return
	}
	b.UnconfirmedPermits -= permits
}

func matchesDigest(payload, hash []byte) bool {
	digest := sha256.Sum256(payload)
	return bytes.Equal(hash, digest[:])
}
