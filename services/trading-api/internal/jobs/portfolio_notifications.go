package jobs

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

type PortfolioNotification struct {
	ID         int64
	JobID      string
	Status     string
	Request    []byte
	StartedAt  *time.Time
	SnapshotAt *time.Time
	MarketAsOf *time.Time
	StopReason string
}

func (s *Store) NextPortfolioNotification(ctx context.Context, accountID, registrySHA string) (PortfolioNotification, error) {
	var event PortfolioNotification
	err := s.pool.QueryRow(ctx, `SELECT n.event_id, n.job_id::text, n.status,
			CASE WHEN n.status = 'leased' THEN j.request END, a.started_at, p.snapshot_at, p.market_as_of,
			CASE WHEN n.status = j.status THEN coalesce(j.stop_reason, '') ELSE '' END
		FROM research_portfolio_notifications n JOIN research_jobs j ON j.id = n.job_id
		LEFT JOIN research_job_attempts a ON n.status = 'leased' AND a.job_id = n.job_id AND a.attempt = 1
		LEFT JOIN LATERAL (
			SELECT snapshot_at, market_as_of FROM research_portfolio_refresh
			WHERE account_id = n.account_id AND job_id = n.job_id LIMIT 1
		) p ON n.status = 'leased'
		WHERE n.account_id = $1 AND j.identity_registry_sha256 = $2 AND n.delivered_at IS NULL
		ORDER BY n.event_id LIMIT 1`, accountID, registrySHA).
		Scan(&event.ID, &event.JobID, &event.Status, &event.Request, &event.StartedAt, &event.SnapshotAt, &event.MarketAsOf, &event.StopReason)
	if errors.Is(err, pgx.ErrNoRows) {
		return PortfolioNotification{}, ErrNotFound
	}
	return event, err
}

func (s *Store) AckPortfolioNotification(ctx context.Context, accountID, registrySHA string, id int64) error {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	tag, err := tx.Exec(ctx, `UPDATE research_portfolio_notifications n
		SET delivered_at = coalesce(n.delivered_at, clock_timestamp())
		FROM research_jobs j WHERE j.id = n.job_id AND n.event_id = $1 AND n.account_id = $2
			AND j.identity_registry_sha256 = $3`, id, accountID, registrySHA)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return tx.Commit(ctx)
}
