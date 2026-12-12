package jobs

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

type PortfolioNotification struct {
	ID     int64
	JobID  string
	Status string
}

func (s *Store) NextPortfolioNotification(ctx context.Context, accountID, registrySHA string) (PortfolioNotification, error) {
	var event PortfolioNotification
	err := s.pool.QueryRow(ctx, `SELECT n.event_id, n.job_id::text, n.status
		FROM research_portfolio_notifications n JOIN research_jobs j ON j.id = n.job_id
		WHERE n.account_id = $1 AND j.identity_registry_sha256 = $2 AND n.delivered_at IS NULL
		ORDER BY n.event_id LIMIT 1`, accountID, registrySHA).Scan(&event.ID, &event.JobID, &event.Status)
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
