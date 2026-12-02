package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"
)

const scheduleReadyFile = "/tmp/jupiter-autotrade-ready"

func scheduleHealth() error {
	if _, err := os.Stat(scheduleReadyFile); err != nil {
		return errors.New("scheduled Jupiter trading is not ready")
	}
	return nil
}

func serveSchedule(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string) error {
	if err := os.Remove(scheduleReadyFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("cannot clear scheduled Jupiter readiness")
	}
	reconcileCtx, stopReconcile := context.WithCancel(ctx)
	var reconciliation sync.WaitGroup
	defer func() {
		stopReconcile()
		reconciliation.Wait()
	}()
	reconciliation.Go(func() {
		runScheduledJob(reconcileCtx, "reconcile", 5*time.Minute, 2*time.Minute, func(ctx context.Context) error {
			return reconcile(ctx, getenv, accountDSN, executionDSN)
		})
	})
	for ctx.Err() == nil {
		startup, cancel := context.WithTimeout(ctx, time.Minute)
		err := scheduled(startup, getenv, accountDSN, executionDSN, true)
		cancel()
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		slog.Error("scheduled Jupiter preflight failed", "error", err)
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
	runScheduledJob(ctx, "tick", time.Hour, 7*time.Minute, func(ctx context.Context) error {
		return tickOnce(ctx, getenv, accountDSN, executionDSN, false)
	})
	return nil
}

func runScheduledJob(ctx context.Context, name string, interval, offset time.Duration, job func(context.Context) error) {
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
		}
	}
}

func nextScheduledRun(now time.Time, interval, offset time.Duration) time.Time {
	next := now.UTC().Truncate(interval).Add(offset)
	if !next.After(now) {
		next = next.Add(interval)
	}
	return next
}
