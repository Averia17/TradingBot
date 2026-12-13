package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
	"tradingbot/venue-quotes/internal/yahoo_finance"
)

const shadowUSDCEnv = "TRADINGBOT_JUPITER_SHADOW_USDC_RAW"

func observeShadowExits(ctx context.Context, getenv func(string) string, accountDSN string) {
	budget, err := jupiter_autotrade.ShadowProbeAmount(getenv(shadowUSDCEnv))
	if err != nil || budget == "" {
		return
	}
	market := jupiter.New("")
	defer market.CloseIdleConnections()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	var failed bool
	for ctx.Err() == nil {
		err := collectShadowExits(ctx, getenv, accountDSN, market)
		if err != nil && !failed && ctx.Err() == nil {
			slog.Warn("shadow outcome collection unavailable", "error", err)
		}
		failed = err != nil
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func collectShadowExits(ctx context.Context, getenv func(string) string, accountDSN string, market jupiter_autotrade.ShadowQuoter) error {
	config, err := readConfig(getenv(configEnv), "")
	if err != nil {
		return err
	}
	connect, cancel := context.WithTimeout(ctx, 3*time.Second)
	journal, err := jupiter_autotrade.OpenPostgres(connect, accountDSN)
	cancel()
	if err != nil {
		return err
	}
	defer journal.Close()
	reference, closeReference := newShadowExitReference(getenv, config.Owner)
	defer closeReference()
	for range 8 {
		probe, cancel := context.WithTimeout(ctx, 30*time.Second)
		now := time.Now()
		collected, err := journal.CollectShadowOutcome(probe, market, config.Owner, now, reference)
		if err == nil && !collected {
			collected, err = journal.CollectShadowVariant(probe, market, config.Owner, now)
		}
		if err == nil && !collected {
			collected, err = journal.CollectShadowCheckpoint(probe, market, config.Owner, now, func() (string, jupiter_autotrade.ResearchReference, error) {
				var ref jupiter_autotrade.ResearchConfig
				err := readMarketReference(config.ArchiveRoot, config.MarketInputRef, &ref)
				return config.ArchiveRoot, ref.DataManifest, err
			})
		}
		cancel()
		if err != nil || !collected {
			return err
		}
	}
	return nil
}

func newShadowExitReference(getenv func(string) string, owner string) (*jupiter_autotrade.ShadowReferenceSource, func()) {
	key, keyErr := secret_file.Value(getenv, jupiter.APIKeyEnv)
	rpc, rpcErr := secret_file.Value(getenv, rpcEnv)
	if keyErr != nil || key == "" || rpcErr != nil {
		return nil, func() {}
	}
	chain, err := solana_balance.New(rpc, owner, 0)
	if err != nil {
		return nil, func() {}
	}
	yahoo, rates := yahoo_finance.New(), jupiter.New(key)
	return &jupiter_autotrade.ShadowReferenceSource{Stock: yahoo.RegularTrade, Mint: chain.XStockMint, FX: rates.Price}, func() {
		yahoo.CloseIdleConnections()
		rates.CloseIdleConnections()
		chain.CloseIdleConnections()
	}
}

func newShadowObserver(journal *jupiter_autotrade.Postgres, config settings, getenv func(string) string, rates *jupiter.Client,
	chain *solana_balance.Client) (
	func(context.Context, jupiter_autotrade.ResearchJob, <-chan jupiter_autotrade.ResearchPoll), func(),
) {
	budget, err := jupiter_autotrade.ShadowProbeAmount(getenv(shadowUSDCEnv))
	if err != nil {
		slog.Warn("shadow research probe amount is invalid")
	}
	if budget == "" {
		return nil, func() {}
	}
	profiles := make([]jupiter_autotrade.ResearchConfig, 0, len(config.Profiles))
	for _, profile := range config.Profiles {
		profiles = append(profiles, profile.Research)
	}
	market := jupiter.New("")
	yahoo := yahoo_finance.New()
	reference := &jupiter_autotrade.ShadowReferenceSource{Stock: yahoo.RegularTrade, Mint: chain.XStockMint, FX: rates.Price}
	var observations sync.WaitGroup
	return func(ctx context.Context, job jupiter_autotrade.ResearchJob, result <-chan jupiter_autotrade.ResearchPoll) {
			observations.Go(func() {
				if err := journal.ObserveShadow(ctx, market, job, config.ArchiveRoot, profiles, budget, result, reference); err != nil {
					slog.Warn("shadow research observation unavailable", "job_id", job.ID, "error", err)
				}
			})
		}, func() {
			observations.Wait()
			market.CloseIdleConnections()
			yahoo.CloseIdleConnections()
		}
}

func writeShadowObservations(ctx context.Context, getenv func(string) string, output io.Writer, before *time.Time, summary bool) error {
	timeout := 10 * time.Second
	if summary {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	config, err := readConfig(getenv(configEnv), "")
	if err != nil {
		return err
	}
	dsn, err := secret_file.DatabaseURL(getenv, accountDBEnv)
	if err != nil {
		return err
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		return err
	}
	defer journal.Close()
	windows, err := journal.RecentShadowWindows(ctx, config.Owner, before)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(output)
	if summary {
		for len(windows) < 1000 && len(windows) > 0 && len(windows)%100 == 0 {
			older, err := journal.RecentShadowWindows(ctx, config.Owner, &windows[len(windows)-1].Slot)
			if err != nil {
				return err
			}
			if len(older) == 0 {
				break
			}
			windows = append(windows, older...)
		}
		report, err := jupiter_autotrade.SummarizeShadowWindows(windows)
		if err != nil {
			return err
		}
		return encoder.Encode(report)
	}
	for _, window := range windows {
		if err := encoder.Encode(window); err != nil {
			return err
		}
	}
	return nil
}
