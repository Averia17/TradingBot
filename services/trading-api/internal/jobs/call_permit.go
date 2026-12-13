package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
)

var ErrCallPermitMismatch = errors.New("research result usage differs from attempt's durable call permits")

type CallPermit struct {
	JobID     string
	CallID    string
	Attempt   int
	Remaining *int // Present only on historical receipts issued under a quota.
}

// AuthorizeCall registers an invocation before it is sent to the provider.
// The same call ID can replay only its own active attempt's receipt.
func (s *Store) AuthorizeCall(ctx context.Context, jobID, workerID, token, callID string) (CallPermit, bool, error) {
	job, err := s.beginWorkerJob(ctx, jobID, "call authorization")
	if err != nil {
		return CallPermit{}, false, err
	}
	defer rollback(job.tx)
	lease, _, err := job.workerLease(ctx, workerID, token)
	if err != nil {
		return CallPermit{}, false, err
	}
	grant := CallPermit{JobID: job.id, CallID: callID}
	var leaseActive bool
	err = job.tx.QueryRow(ctx, `SELECT attempt, remaining_llm_calls, clock_timestamp() < $3::timestamptz
		FROM research_call_permits WHERE job_id = $1 AND call_id = $2`, job.id, callID, lease.ExpiresAt).
		Scan(&grant.Attempt, &grant.Remaining, &leaseActive)
	if err == nil {
		if !leaseActive {
			return CallPermit{}, false, ErrLeaseConflict
		}
		if grant.Attempt != lease.Attempt {
			return CallPermit{}, false, ErrConflict
		}
		return grant, false, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return CallPermit{}, false, fmt.Errorf("look up committed research call permit: %w", err)
	}
	if _, err := readJobInputs(ctx, job.tx, job.id); err != nil {
		return CallPermit{}, false, err
	}
	err = job.tx.QueryRow(ctx, `WITH measured AS MATERIALIZED (SELECT clock_timestamp() AS now)
		INSERT INTO research_call_permits (job_id, attempt, call_id, granted_at)
		SELECT $1, $2, $3, now FROM measured WHERE now < $4::timestamptz
		RETURNING attempt`, job.id, lease.Attempt, callID, lease.ExpiresAt).Scan(&grant.Attempt)
	if errors.Is(err, pgx.ErrNoRows) {
		return CallPermit{}, false, ErrLeaseConflict
	}
	if err != nil {
		return CallPermit{}, false, fmt.Errorf("persist research call permit: %w", err)
	}
	if err := job.tx.Commit(ctx); err != nil {
		return CallPermit{}, false, fmt.Errorf("commit research call permit: %w", err)
	}
	return grant, true, nil
}
