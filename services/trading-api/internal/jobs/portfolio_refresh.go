package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

type RefreshJob struct {
	JobID  string
	Status string
}

type RefreshInput struct {
	CreateJob
	MarketAsOf        time.Time
	WatchlistRevision int64
}

var (
	ErrWatchlistRefreshPending  = errors.New("a refresh for a previous watchlist is still active")
	errPortfolioRefreshExpiring = errors.New("active portfolio refresh has too little snapshot lifetime for the scheduled run")
)

type PortfolioRefreshReceipt struct {
	Job        Job
	Result     Result
	SnapshotAt time.Time
	MarketAsOf time.Time
	StartedAt  time.Time
	Stage      string
	StopReason string
}

// StartPortfolioRefresh commits a research-only job and its request binding
// together. A nil input checks for a replay or an active job before the caller
// reads Accounts and the market archive.
func (s *Store) StartPortfolioRefresh(ctx context.Context, accountID, registrySHA, requestID string, input *RefreshInput,
	maxSnapshotAge time.Duration, scheduled bool) (RefreshJob, error) {
	if !paperDispatchUUID.MatchString(accountID) || !validDispatchRequestID(requestID) ||
		!registryDigest.MatchString(registrySHA) || maxSnapshotAge <= 0 {
		return RefreshJob{}, ErrConflict
	}
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return RefreshJob{}, err
	}
	defer rollback(tx)
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 737298))", accountID); err != nil {
		return RefreshJob{}, err
	}
	var job RefreshJob
	var replayRegistry string
	err = tx.QueryRow(ctx, `SELECT j.id::text, j.status, j.identity_registry_sha256
		FROM research_portfolio_refresh p JOIN research_jobs j ON j.id=p.job_id
		WHERE p.account_id=$1 AND p.request_id=$2`, accountID, requestID).
		Scan(&job.JobID, &job.Status, &replayRegistry)
	if err == nil {
		if replayRegistry != registrySHA {
			return RefreshJob{}, ErrConflict
		}
		return job, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return RefreshJob{}, err
	}
	var revision int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM research_portfolio_watchlists WHERE account_id=$1 FOR SHARE`,
		accountID).Scan(&revision); err != nil {
		return RefreshJob{}, err
	}
	var snapshotAt, marketAsOf time.Time
	var activeRevision int64
	var expiresSoon bool
	var minRemaining time.Duration
	if scheduled {
		minRemaining = min(maxSnapshotAge, maxProviderAttemptDuration)
	}
	err = tx.QueryRow(ctx, `SELECT j.id::text, j.status, p.snapshot_at, p.market_as_of, p.watchlist_revision,
			p.snapshot_at + make_interval(secs => $3) <= statement_timestamp() + make_interval(secs => $4)
		FROM research_portfolio_refresh p JOIN research_jobs j ON j.id=p.job_id
		WHERE p.account_id=$1 AND j.identity_registry_sha256=$2 AND j.status IN ('queued','leased')
			AND p.snapshot_at > statement_timestamp() - make_interval(secs => $3)
		ORDER BY p.snapshot_at DESC, j.id DESC LIMIT 1`, accountID, registrySHA, maxSnapshotAge.Seconds(), minRemaining.Seconds()).
		Scan(&job.JobID, &job.Status, &snapshotAt, &marketAsOf, &activeRevision, &expiresSoon)
	if err == nil && activeRevision != revision {
		return RefreshJob{}, ErrWatchlistRefreshPending
	}
	if err == nil && expiresSoon {
		// Leave the hourly request unbound so it can prepare a fresh snapshot after the active job ends.
		return RefreshJob{}, errPortfolioRefreshExpiring
	}
	created := errors.Is(err, pgx.ErrNoRows)
	if created {
		if input == nil {
			return RefreshJob{}, ErrNotFound
		}
		if input.WatchlistRevision != revision {
			return RefreshJob{}, ErrConflict
		}
		job, snapshotAt, err = insertPortfolioRefreshJob(ctx, tx, *input, registrySHA, maxSnapshotAge)
		marketAsOf = input.MarketAsOf
	}
	if err != nil {
		return RefreshJob{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO research_portfolio_refresh (account_id, request_id, job_id, snapshot_at, market_as_of, watchlist_revision)
		VALUES ($1,$2,$3,$4,$5,$6)`, accountID, requestID, job.JobID, snapshotAt, marketAsOf, revision); err != nil {
		return RefreshJob{}, err
	}
	if created {
		event := portfolioDispatch{Version: "1.0", RequestID: requestID, JobID: job.JobID, AccountID: accountID}
		if err := s.enqueuePortfolioDispatch(ctx, tx, event); err != nil {
			return RefreshJob{}, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return RefreshJob{}, err
	}
	return job, nil
}

func insertPortfolioRefreshJob(ctx context.Context, tx pgx.Tx, input RefreshInput, registrySHA string,
	maxSnapshotAge time.Duration) (RefreshJob, time.Time, error) {
	scope, err := researchClaimScope(input.Request)
	var snapshot struct {
		AsOf time.Time `json:"as_of"`
	}
	if err != nil || scope != (claimScope{registrySHA, ProviderAnalysisMode}) ||
		input.PaperDispatch != nil || json.Unmarshal(input.Snapshot, &snapshot) != nil || snapshot.AsOf.IsZero() ||
		input.MarketAsOf.IsZero() || input.MarketAsOf.After(snapshot.AsOf) {
		return RefreshJob{}, time.Time{}, ErrConflict
	}
	var now time.Time
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
		return RefreshJob{}, time.Time{}, err
	}
	if snapshot.AsOf.After(now) || !snapshot.AsOf.Add(maxSnapshotAge).After(now) {
		return RefreshJob{}, time.Time{}, ErrAdmissionDeadline
	}
	job, created, err := insertJob(ctx, tx, input.CreateJob, scope, false, nil)
	if err == nil && !created {
		err = ErrConflict
	}
	return RefreshJob{JobID: job.ID, Status: job.Status}, snapshot.AsOf, err
}

// GetPortfolioRefresh allows lookup of a refresh receipt only within the
// configured account and registry. Completed payloads come from the job result
// for this exact receipt.
func (s *Store) GetPortfolioRefresh(ctx context.Context, accountID, registrySHA, jobID string) (PortfolioRefreshReceipt, error) {
	if !paperDispatchUUID.MatchString(accountID) || !paperDispatchUUID.MatchString(jobID) || !registryDigest.MatchString(registrySHA) {
		return PortfolioRefreshReceipt{}, ErrNotFound
	}
	var receipt PortfolioRefreshReceipt
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var marketAsOf, snapshotAt time.Time
		var stopReason string
		err := tx.QueryRow(ctx, `SELECT p.market_as_of, p.snapshot_at, coalesce(j.stop_reason, '')
			FROM research_jobs j JOIN research_portfolio_refresh p ON p.job_id=j.id
			WHERE j.id=$1 AND j.identity_registry_sha256=$2 AND j.analysis_mode=$3 AND p.account_id=$4
			LIMIT 1`, jobID, registrySHA, ProviderAnalysisMode, accountID).Scan(&marketAsOf, &snapshotAt, &stopReason)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		receipt, err = readPortfolioRefreshReceipt(ctx, tx, jobID, snapshotAt, marketAsOf)
		receipt.StopReason = stopReason
		if err != nil || receipt.Job.Status != "leased" {
			return err
		}
		return tx.QueryRow(ctx, `SELECT first_attempt.started_at,
			CASE WHEN a.expires_at <= statement_timestamp() THEN 'lease_expired'
			     WHEN u.call_id IS NOT NULL THEN 'provider_finished'
			     WHEN p.call_id IS NOT NULL THEN 'awaiting_provider'
			     ELSE 'preparing_inputs' END
			FROM research_jobs j
			JOIN research_job_attempts first_attempt ON first_attempt.job_id = j.id AND first_attempt.attempt = 1
			JOIN research_job_attempts a ON a.job_id = j.id AND a.attempt = j.attempt_count
			LEFT JOIN research_call_permits p ON p.job_id = a.job_id AND p.attempt = a.attempt
			LEFT JOIN research_call_usage u ON u.job_id = p.job_id AND u.call_id = p.call_id
			WHERE j.id = $1`, jobID).Scan(&receipt.StartedAt, &receipt.Stage)
	})
	return receipt, err
}

func readPortfolioRefreshReceipt(ctx context.Context, tx pgx.Tx, jobID string, snapshotAt, marketAsOf time.Time) (PortfolioRefreshReceipt, error) {
	inputs, err := readJobInputs(ctx, tx, jobID)
	if err != nil {
		return PortfolioRefreshReceipt{}, err
	}
	if !inputs.snapshotAt.Equal(snapshotAt) || marketAsOf.IsZero() || marketAsOf.After(snapshotAt) {
		return PortfolioRefreshReceipt{}, errors.New("portfolio refresh snapshot does not match research job")
	}
	receipt := PortfolioRefreshReceipt{Job: inputs.Job, SnapshotAt: inputs.snapshotAt, MarketAsOf: marketAsOf.UTC()}
	if receipt.Job.Status == "completed" {
		receipt.Result, err = readResult(tx.QueryRow(ctx, selectResult, jobID))
	}
	return receipt, err
}
