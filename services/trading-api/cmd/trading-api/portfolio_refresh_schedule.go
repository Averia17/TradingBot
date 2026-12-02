package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tradingbot/trading-api/internal/jobs"
)

const portfolioRefreshIntervalEnv = "TRADINGBOT_RESEARCH_REFRESH_INTERVAL"

func portfolioRefreshInterval(value string) (time.Duration, error) {
	if value == "" || value == "0" {
		return 0, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil || interval < time.Second {
		return 0, errors.New(portfolioRefreshIntervalEnv + " must be 0 or a duration of at least 1s")
	}
	return interval, nil
}

func portfolioRefreshRequestID(slot time.Time) string {
	digest := sha256.Sum256([]byte("tradingbot/portfolio-research-refresh/v1/" + slot.UTC().Format(time.RFC3339Nano)))
	digest[6] = (digest[6] & 0x0f) | 0x80
	digest[8] = (digest[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
}

func runPortfolioRefreshSchedule(ctx context.Context, interval time.Duration,
	start func(context.Context, string) (jobs.RefreshJob, error)) {
	slog.Info("scheduled portfolio research enabled", "interval", interval)
	for ctx.Err() == nil {
		now := time.Now().UTC()
		slot := now.Truncate(interval).Add(interval)
		timer := time.NewTimer(slot.Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return
		}
		job, err := start(ctx, portfolioRefreshRequestID(slot))
		if err != nil {
			slog.Warn("scheduled portfolio research unavailable", "slot", slot, "error", err)
			continue
		}
		slog.Info("scheduled portfolio research recorded", "slot", slot, "job_id", job.JobID, "status", job.Status)
	}
}
