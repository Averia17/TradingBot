package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
)

const scheduleReadyFile = "/tmp/jupiter-autotrade-ready"

func scheduleHealth() error {
	if _, err := os.Stat(scheduleReadyFile); err != nil {
		return errors.New("scheduled Jupiter trading is not ready")
	}
	return nil
}

func serveSchedule(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string, report alertReporter) error {
	if err := os.Remove(scheduleReadyFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot clear scheduled Jupiter readiness")
	}
	closeHealth, err := startHealth(getenv, accountDSN, executionDSN)
	if err != nil {
		slog.Error("scheduled Jupiter health endpoint unavailable", "error", err)
	} else {
		defer closeHealth()
	}
	reconcileCtx, stopReconcile := context.WithCancel(ctx)
	var reconciliation sync.WaitGroup
	defer func() {
		stopReconcile()
		reconciliation.Wait()
	}()
	reconciliation.Go(func() {
		runScheduledJob(reconcileCtx, "reconcile", 5*time.Minute, 2*time.Minute, report, func(ctx context.Context) error {
			return reconcile(ctx, getenv, accountDSN, executionDSN, report)
		})
	})
	for ctx.Err() == nil {
		startup, cancel := context.WithTimeout(ctx, time.Minute)
		err := scheduled(startup, getenv, accountDSN, executionDSN, true, nil, report)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		slog.Error("scheduled Jupiter preflight failed", "error", err)
		report(ctx, "startup_preflight_failed", alertSlot(time.Now()))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(time.Minute):
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	if err := os.WriteFile(scheduleReadyFile, []byte("ready\n"), 0600); err != nil {
		return errors.New("cannot publish scheduled Jupiter readiness")
	}
	defer func() { _ = os.Remove(scheduleReadyFile) }()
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
	runScheduledJob(ctx, "tick", time.Hour, 7*time.Minute, report, func(ctx context.Context) error {
		return tickOnce(ctx, getenv, accountDSN, executionDSN, false, report)
	})
	return nil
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
		query, cancel := context.WithTimeout(ctx, 2*time.Second)
		review, err := control.Approved(query)
		cancel()
		if err == nil && review != nil {
			dispatch, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			err = scheduled(dispatch, getenv, accountDSN, executionDSN, false, review, report)
			cancel()
		}
		if err != nil && !failed && ctx.Err() == nil {
			slog.Error("Jupiter approval dispatch unavailable", "error", err)
			report(ctx, "approval_dispatch_failed", alertSlot(time.Now()))
		}
		failed = err != nil
	}
}

func runScheduledJob(ctx context.Context, name string, interval, offset time.Duration, report alertReporter, job func(context.Context) error) {
	for ctx.Err() == nil {
		next := nextScheduledRun(time.Now(), interval, offset)
		timer := time.NewTimer(time.Until(next))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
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
