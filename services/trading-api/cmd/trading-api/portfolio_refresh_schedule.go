package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"time"

	"tradingbot/trading-api/internal/jobs"
)

const (
	portfolioRefreshInterval = time.Hour
	portfolioRefreshRetry    = 15 * time.Second
)

func portfolioRefreshRequestID(slot time.Time) string {
	digest := sha256.Sum256([]byte("tradingbot/portfolio-research-refresh/v1/" + slot.UTC().Format(time.RFC3339Nano)))
	digest[6] = (digest[6] & 0x0f) | 0x80
	digest[8] = (digest[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
}

func runPortfolioRefreshSchedule(ctx context.Context,
	start func(context.Context, string) (jobs.RefreshJob, error)) {
	slog.Info("scheduled portfolio research enabled", "interval", portfolioRefreshInterval)
	for ctx.Err() == nil {
		slot := time.Now().UTC().Truncate(portfolioRefreshInterval)
		next := slot.Add(portfolioRefreshInterval)
		job, err := start(ctx, portfolioRefreshRequestID(slot))
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			slog.Warn("scheduled portfolio research unavailable", "slot", slot, "error", err)
			if retry := time.Now().Add(portfolioRefreshRetry); retry.Before(next) {
				next = retry
			}
		} else {
			slog.Info("scheduled portfolio research recorded", "slot", slot, "job_id", job.JobID, "status", job.Status)
		}
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}
