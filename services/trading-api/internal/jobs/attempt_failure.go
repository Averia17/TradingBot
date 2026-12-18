package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	LeaseExpiredCode       = "research_lease_expired"
	providerBadRequestCode = "provider_bad_request"
)

var attemptFailureCode = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// FailAttempt records worker diagnostics before releasing the job for retry.
// The original expiry still paces that retry. A provider rejection is terminal.
func (s *Store) FailAttempt(ctx context.Context, jobID, workerID, token, code string) error {
	if !attemptFailureCode.MatchString(code) || code == LeaseExpiredCode {
		return ErrConflict
	}
	job, err := s.beginWorkerJob(ctx, jobID, "fail attempt")
	if err != nil {
		return err
	}
	defer rollback(job.tx)
	var existing *string
	var reporting bool
	err = job.tx.QueryRow(ctx, `SELECT a.failure_code, j.attempt_reporting
		FROM research_job_attempts a JOIN research_jobs j ON j.id = a.job_id
		WHERE a.job_id = $1 AND a.worker_id = $2 AND a.lease_token = $3`, jobID, workerID, token).
		Scan(&existing, &reporting)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLeaseConflict
	}
	if err != nil {
		return fmt.Errorf("read reported research failure: %w", err)
	}
	if !reporting || existing != nil && *existing == LeaseExpiredCode {
		return ErrLeaseConflict
	}
	if existing != nil {
		if *existing != code {
			return ErrConflict
		}
		return nil
	}
	if _, _, err := job.workerLease(ctx, workerID, token); err != nil {
		return err
	}
	tag, err := job.tx.Exec(ctx, `WITH measured AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE research_job_attempts a SET failure_code = $3, failure_recorded_at = measured.now
		FROM measured WHERE a.job_id = $1 AND a.attempt = $2 AND measured.now < a.expires_at`,
		jobID, job.attempt, code)
	if err != nil {
		return fmt.Errorf("record research attempt failure: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrLeaseConflict
	}
	var terminal stopReason
	switch {
	case code == providerBadRequestCode || strings.HasPrefix(code, providerBadRequestCode+"_"):
		terminal = stopProviderBadRequest
	case job.attempt >= maxReportedAttempts:
		terminal = stopAttemptsExhausted
	}
	if terminal != "" {
		if err := job.setStatus(ctx, "failed", terminal); err != nil {
			return err
		}
	}
	return job.tx.Commit(ctx)
}

func (j lockedJob) recordExpiredAttempt(ctx context.Context) error {
	_, err := j.tx.Exec(ctx, `UPDATE research_job_attempts
		SET failure_code = $3, failure_recorded_at = clock_timestamp()
		WHERE job_id = $1 AND attempt = $2 AND failure_code IS NULL AND expires_at <= clock_timestamp()`,
		j.id, j.attempt, LeaseExpiredCode)
	return err
}

// RunAttemptAlerts observes abandoned leases even when no replacement worker
// is polling. Diagnostics stay pending until the operations outbox accepts them.
func (s *Store) RunAttemptAlerts(ctx context.Context, report func(context.Context, string, string) bool) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		if err := s.publishAttemptAlerts(ctx, report); err != nil && ctx.Err() == nil {
			slog.Warn("research attempt alerts pending", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Store) publishAttemptAlerts(ctx context.Context, report func(context.Context, string, string) bool) error {
	dbCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, err := s.pool.Exec(dbCtx, `WITH expired AS (
		SELECT j.id, j.attempt_count FROM research_jobs j JOIN research_job_attempts a
		ON a.job_id = j.id AND a.attempt = j.attempt_count
		WHERE j.status = 'leased' AND j.attempt_reporting
			AND a.failure_code IS NULL AND a.expires_at <= statement_timestamp()
		ORDER BY a.expires_at, j.id LIMIT 32 FOR UPDATE OF j SKIP LOCKED
	)
	UPDATE research_job_attempts a SET failure_code = $1, failure_recorded_at = clock_timestamp()
	FROM expired WHERE a.job_id = expired.id AND a.attempt = expired.attempt_count
		AND a.failure_code IS NULL AND a.expires_at <= clock_timestamp()`, LeaseExpiredCode)
	cancel()
	if err != nil {
		return fmt.Errorf("record expired research leases: %w", err)
	}
	for range 32 {
		dbCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var id, code string
		var attempt int
		err := s.pool.QueryRow(dbCtx, `SELECT job_id::text, attempt, failure_code FROM research_job_attempts
			WHERE failure_recorded_at IS NOT NULL AND failure_delivered_at IS NULL
			ORDER BY failure_recorded_at, job_id, attempt LIMIT 1`).Scan(&id, &attempt, &code)
		cancel()
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read pending research alert: %w", err)
		}
		if !report(ctx, code, fmt.Sprintf("%s:%d", id, attempt)) {
			return nil
		}
		dbCtx, cancel = context.WithTimeout(ctx, 3*time.Second)
		_, err = s.pool.Exec(dbCtx, `UPDATE research_job_attempts SET failure_delivered_at = clock_timestamp()
			WHERE job_id = $1 AND attempt = $2 AND failure_delivered_at IS NULL`, id, attempt)
		cancel()
		if err != nil {
			return fmt.Errorf("acknowledge research attempt alert: %w", err)
		}
	}
	return nil
}
