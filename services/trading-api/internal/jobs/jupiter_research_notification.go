package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/goware/pgqueue"
	"github.com/jackc/pgx/v5"

	"tradingbot/trading-api/internal/contract"
)

type jupiterResearchStart struct {
	JobID string `json:"job_id"`
}

var jupiterResearchStartJob = pgqueue.JobSpec[jupiterResearchStart]{
	Queue:          "jupiter_research_started",
	HashFn:         func(event jupiterResearchStart) *string { return &event.JobID },
	PollInterval:   time.Second,
	MaxRetries:     120,
	RetryDelay:     5 * time.Second,
	LeaseDuration:  30 * time.Second,
	FinalizeBuffer: 8 * time.Second,
}

func (s *Store) enqueueJupiterResearchStart(ctx context.Context, tx pgx.Tx, job Job) error {
	var request struct {
		StrategyProfile contract.ResearchStrategyProfile `json:"strategy_profile"`
		FollowUp        json.RawMessage                  `json:"follow_up_observation"`
	}
	if err := json.Unmarshal(job.Request, &request); err != nil {
		return fmt.Errorf("read research strategy for start notification: %w", err)
	}
	if request.StrategyProfile != contract.JupiterPortfolioProfile || len(request.FollowUp) != 0 {
		return nil
	}
	var paper bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM research_portfolio_refresh WHERE job_id = $1)
		OR EXISTS (SELECT 1 FROM research_paper_dispatch WHERE job_id = $1)`, job.ID).Scan(&paper); err != nil {
		return fmt.Errorf("check research job for paper linkage: %w", err)
	}
	if paper {
		return nil
	}
	if _, err := pgqueue.EnqueueTx(ctx, s.portfolioQueue, tx, jupiterResearchStartJob, jupiterResearchStart{JobID: job.ID}); err != nil {
		return fmt.Errorf("enqueue Jupiter research start notification: %w", err)
	}
	return nil
}

// RunJupiterResearchStarts hands committed first-lease events to the operations outbox.
func (s *Store) RunJupiterResearchStarts(ctx context.Context, report func(context.Context, string, string) bool) {
	retryResearchQueue(ctx, "publish Jupiter research start", func(ctx context.Context) error {
		worker := pgqueue.NewWorker(s.portfolioQueue, pgqueue.WithReapInterval(5*time.Second))
		if err := pgqueue.Register(worker, jupiterResearchStartJob, jupiterResearchStartPublisher{report}); err != nil {
			return err
		}
		return worker.Start(ctx)
	})
}

type jupiterResearchStartPublisher struct {
	report func(context.Context, string, string) bool
}

func (p jupiterResearchStartPublisher) RunTask(ctx context.Context, task *pgqueue.Job[jupiterResearchStart]) pgqueue.Result {
	if !p.report(ctx, "jupiter_research_started", task.Payload.JobID) {
		return pgqueue.Retry(errors.New("Jupiter research start not confirmed by operations outbox"))
	}
	return pgqueue.Done()
}
