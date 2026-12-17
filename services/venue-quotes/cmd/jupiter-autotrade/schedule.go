package main

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
)

func serveSchedule(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string, report alertReporter) error {
	var ready atomic.Bool
	closeHealth, err := startHealth(getenv, accountDSN, executionDSN, ready.Load)
	if err != nil {
		return err
	}
	defer closeHealth()
	defer ready.Store(false)
	reconcileCtx, stopReconcile := context.WithCancel(ctx)
	var reconciliation sync.WaitGroup
	defer func() {
		stopReconcile()
		reconciliation.Wait()
	}()
	reconciliation.Go(func() {
		nextReconciliation := func(now time.Time) time.Time {
			return nextScheduledRun(now, 5*time.Minute, 2*time.Minute)
		}
		runScheduledJob(reconcileCtx, "reconcile", nextReconciliation, report, func(ctx context.Context) error {
			return reconcile(ctx, getenv, accountDSN, executionDSN, report)
		})
	})
	reconciliation.Go(func() {
		observeShadowExits(reconcileCtx, getenv, accountDSN)
	})
	// Startup can become ready outside market hours. Each trade still starts
	// only at a research occurrence allowed by the market calendar.
	const preflightGrace = 90 * time.Second
	alertAt := time.Now().Add(preflightGrace)
	retryDelay := 2 * time.Second
	for ctx.Err() == nil {
		startup, cancel := context.WithTimeout(ctx, time.Minute)
		err := scheduled(startup, getenv, accountDSN, executionDSN, true, nil, nil, report)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		if !time.Now().Before(alertAt) {
			slog.Error("scheduled Jupiter preflight failed", "error", err)
			report(ctx, "startup_preflight_failed", alertSlot(time.Now()))
			retryDelay = time.Minute
		}
		if !waitUntil(ctx, time.Now().Add(retryDelay)) {
			return nil
		}
		if retryDelay < time.Minute {
			retryDelay = min(retryDelay*2, 15*time.Second)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	ready.Store(true)
	reconciliation.Go(func() {
		for reconcileCtx.Err() == nil {
			err := deliverSettlementNotices(reconcileCtx, getenv, accountDSN, executionDSN)
			if reconcileCtx.Err() != nil {
				return
			}
			slog.Error("Jupiter settlement notification worker stopped", "error", err)
			if !waitUntil(reconcileCtx, time.Now().Add(5*time.Second)) {
				return
			}
		}
	})
	reconciliation.Go(func() {
		for reconcileCtx.Err() == nil {
			err := serveResearchFollowUps(reconcileCtx, getenv, accountDSN)
			if reconcileCtx.Err() != nil {
				return
			}
			slog.Error("Jupiter research follow-up worker stopped", "error", err)
			if !waitUntil(reconcileCtx, time.Now().Add(5*time.Second)) {
				return
			}
		}
	})
	reconciliation.Go(func() {
		for reconcileCtx.Err() == nil {
			err := pollApprovedTrades(reconcileCtx, getenv, accountDSN, executionDSN, report)
			if err == nil || reconcileCtx.Err() != nil {
				return
			}
			slog.Error("Jupiter approval dispatch could not connect", "error", err)
			report(ctx, "approval_dispatch_failed", alertSlot(time.Now()))
			select {
			case <-reconcileCtx.Done():
				return
			case <-time.After(5 * time.Second):
			}
		}
	})
	runScheduledJob(ctx, "tick", jupiter_autotrade.NextXStocksResearchRun, report, func(ctx context.Context) error {
		return tickOnce(ctx, getenv, accountDSN, executionDSN, false, report)
	})
	return nil
}

func deliverSettlementNotices(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string) error {
	publish, err := loadOperationReporter(getenv)
	if err != nil {
		return err
	}
	connect, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	journal, err := jupiter_autotrade.OpenPostgres(connect, accountDSN)
	if err != nil {
		return err
	}
	defer journal.Close()
	execution, err := jupiter_execution.OpenPostgres(connect, executionDSN)
	if err != nil {
		return err
	}
	defer execution.Close()
	return journal.RunSettlementNotices(ctx, execution, func(ctx context.Context, intent, message string) error {
		return publish(ctx, "trade_settled", intent, message)
	})
}

func pollApprovedTrades(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string, report alertReporter) error {
	policy, err := jupiter_signer_runtime.ReadOwnerPolicy(getenv)
	if err != nil {
		return err
	}
	connect, cancel := context.WithTimeout(ctx, 5*time.Second)
	journal, err := jupiter_autotrade.OpenPostgres(connect, accountDSN)
	if err != nil {
		cancel()
		return err
	}
	defer journal.Close()
	control, err := openTradeControl(connect, journal, getenv, policy.Owner())
	cancel()
	if err != nil {
		return err
	}
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	var failed bool
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		if err := pollManualBuy(ctx, control, getenv, accountDSN, executionDSN, report); err != nil && ctx.Err() == nil {
			slog.Warn("Jupiter manual buy request failed", "error", err)
		}
		if !jupiter_autotrade.XStocksResearchOpen(time.Now()) {
			continue
		}
		query, cancel := context.WithTimeout(ctx, 2*time.Second)
		review, err := control.Approved(query)
		cancel()
		if err == nil && review != nil {
			dispatch, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			err = scheduled(dispatch, getenv, accountDSN, executionDSN, false, review, nil, report)
			cancel()
		}
		if err != nil && !failed && ctx.Err() == nil {
			slog.Error("Jupiter approval dispatch unavailable", "error", err)
			report(ctx, "approval_dispatch_failed", alertSlot(time.Now()))
		}
		failed = err != nil
	}
}

func runScheduledJob(ctx context.Context, name string, nextRun func(time.Time) time.Time, report alertReporter, job func(context.Context) error) {
	for ctx.Err() == nil {
		next := nextRun(time.Now())
		if next.IsZero() {
			slog.Error("scheduled Jupiter operation has no future calendar slot", "operation", name)
			<-ctx.Done()
			return
		}
		if !waitUntil(ctx, next) {
			return
		}
		// Skip a missed occurrence after suspension or a clock adjustment.
		if ctx.Err() != nil || !time.Now().Truncate(time.Minute).Equal(next) {
			continue
		}
		// Stop scheduling on shutdown and let the bounded operation finish.
		if err := job(context.WithoutCancel(ctx)); err != nil {
			slog.Error("scheduled Jupiter operation failed", "operation", name, "error", err)
			report(ctx, name+"_failed", alertSlot(next))
		}
	}
}

func waitUntil(ctx context.Context, at time.Time) bool {
	timer := time.NewTimer(time.Until(at))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func alertSlot(at time.Time) string {
	return at.UTC().Truncate(time.Hour).Format("20060102T1504Z")
}

func nextScheduledRun(now time.Time, interval, offset time.Duration) time.Time {
	next := now.UTC().Truncate(interval).Add(offset)
	if !next.After(now) {
		next = next.Add(interval)
	}
	return next
}
