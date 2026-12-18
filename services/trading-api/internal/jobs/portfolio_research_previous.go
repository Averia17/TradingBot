package jobs

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"tradingbot/trading-api/internal/contract"
)

// PreviousPortfolioResearch finds the preceding completed report in the same
// owner, identity registry and strategy profile. Request aliases for a refresh
// refer to one result, and single-symbol follow-ups never serve as a baseline.
func (s *Store) PreviousPortfolioResearch(ctx context.Context, accountID, registrySHA, jobID string) (*CompletedResearch, error) {
	if !paperDispatchUUID.MatchString(accountID) || !paperDispatchUUID.MatchString(jobID) || !registryDigest.MatchString(registrySHA) {
		return nil, errors.New("invalid portfolio comparison scope")
	}
	return s.previousPortfolioResult(ctx, selectPreviousPortfolioResearch, accountID, registrySHA, jobID, ProviderAnalysisMode)
}

// PreviousJupiterPortfolioResearch uses the dedicated single-owner Jupiter
// store, with the same identity registry, policy and regular research profile.
func (s *Store) PreviousJupiterPortfolioResearch(ctx context.Context, registrySHA, jobID string) (*CompletedResearch, error) {
	if !paperDispatchUUID.MatchString(jobID) || !registryDigest.MatchString(registrySHA) {
		return nil, errors.New("invalid Jupiter portfolio comparison scope")
	}
	return s.previousPortfolioResult(ctx, selectPreviousJupiterPortfolioResearch, registrySHA, jobID,
		ProviderAnalysisMode, contract.JupiterPortfolioProfile)
}

func (s *Store) previousPortfolioResult(ctx context.Context, query string, args ...any) (*CompletedResearch, error) {
	var previous *CompletedResearch
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var previousID string
		err := tx.QueryRow(ctx, query, args...).Scan(&previousID)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("select previous portfolio research: %w", err)
		}
		item, _, err := readCompletedResearch(ctx, tx, previousID)
		if err != nil {
			return err
		}
		if len(item.Job.Request)+len(item.Result.Payload) > maxResearchReplayBytes {
			return errors.New("previous portfolio research exceeds its payload limit")
		}
		previous = &item
		return nil
	})
	return previous, err
}

const selectPreviousPortfolioResearch = `WITH owner_jobs AS (
	SELECT p.job_id, p.snapshot_at
	FROM research_portfolio_refresh p WHERE p.account_id = $1
	UNION
	SELECT d.job_id, (convert_from(s.payload, 'UTF8')::jsonb->>'as_of')::timestamptz
	FROM research_paper_dispatch d JOIN research_jobs j ON j.id = d.job_id
	JOIN research_snapshots s ON s.id = j.snapshot_id WHERE d.account_id = $1
), candidates AS MATERIALIZED (
	SELECT j.id, p.snapshot_at, r.completed_at, coalesce(request.data->>'strategy_profile', '') AS profile
	FROM owner_jobs p JOIN research_jobs j ON j.id = p.job_id
	JOIN research_job_results r ON r.job_id = j.id AND r.attempt = j.attempt_count
	CROSS JOIN LATERAL (SELECT convert_from(j.request, 'UTF8')::jsonb AS data) request
	WHERE j.identity_registry_sha256 = $2 AND j.analysis_mode = $4 AND j.status = 'completed'
		AND request.data->>'follow_up_observation' IS NULL
)
SELECT previous.id::text FROM candidates AS previous
JOIN candidates AS selected ON selected.id = $3 AND selected.profile = previous.profile
WHERE (previous.snapshot_at, previous.completed_at, previous.id) < (selected.snapshot_at, selected.completed_at, selected.id)
	AND previous.completed_at <= selected.completed_at
ORDER BY previous.snapshot_at DESC, previous.completed_at DESC, previous.id DESC LIMIT 1`

const selectPreviousJupiterPortfolioResearch = `WITH candidates AS MATERIALIZED (
	SELECT j.id, j.created_at, r.completed_at, request.data->>'policy_version' AS policy
	FROM research_jobs j JOIN research_job_results r ON r.job_id = j.id AND r.attempt = j.attempt_count
	CROSS JOIN LATERAL (SELECT convert_from(j.request, 'UTF8')::jsonb AS data) request
	WHERE j.identity_registry_sha256 = $1 AND j.analysis_mode = $3 AND j.status = 'completed'
		AND request.data->>'strategy_profile' = $4 AND request.data->>'follow_up_observation' IS NULL
)
SELECT previous.id::text FROM candidates AS previous
JOIN candidates AS selected ON selected.id = $2 AND selected.policy = previous.policy
WHERE (previous.created_at, previous.id) < (selected.created_at, selected.id)
	AND previous.completed_at <= selected.completed_at
ORDER BY previous.created_at DESC, previous.id DESC LIMIT 1`
