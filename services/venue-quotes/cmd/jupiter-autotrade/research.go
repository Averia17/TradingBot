package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func evaluate(source *jupiter_autotrade.ResearchSource, market *jupiter.Client,
	accounts *jupiter_signing.PostgresReservations, config jupiter_autotrade.ResearchConfig,
	observe func(context.Context, jupiter_autotrade.ResearchJob, <-chan jupiter_autotrade.ResearchPoll),
	followUps func(context.Context, jupiter_autotrade.ResearchJob, jupiter_autotrade.ResearchPoll) error,
) jupiter_autotrade.Evaluate {
	return func(ctx context.Context, slot time.Time, wallet jupiter_autotrade.Wallet) (jupiter_autotrade.Signal, error) {
		job, err := walletResearchJob(ctx, market, accounts, config, slot, wallet)
		if err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		result := jupiter_autotrade.ResearchPoll{Status: "start_failed"}
		if observe != nil {
			outcome := make(chan jupiter_autotrade.ResearchPoll, 1)
			observe(ctx, job, outcome)
			defer func() { outcome <- result }()
		}
		if err := source.Start(ctx, job); err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		result, err = waitForResearch(ctx, source, job)
		if err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		if followUps != nil {
			if err := followUps(ctx, job, result); err != nil {
				slog.Error("cannot schedule Jupiter research follow-ups or brief", "job_id", job.ID, "error", err)
			}
		}
		if result.Signal == nil {
			return jupiter_autotrade.Signal{}, jupiter_autotrade.ErrActionUnsupported
		}
		if result.Signal.AssetMint != "" {
			result.ExecutionWalletSHA = wallet.AssetSnapshotSHA256(result.Signal.AssetMint)
		}
		return *result.Signal, nil
	}
}

func walletResearchJob(ctx context.Context, market *jupiter.Client, accounts *jupiter_signing.PostgresReservations,
	config jupiter_autotrade.ResearchConfig, slot time.Time, wallet jupiter_autotrade.Wallet) (jupiter_autotrade.ResearchJob, error) {
	reserved, err := accounts.ReservedSPLInput(ctx, jupiter_autotrade.USDCMint)
	if err != nil {
		return jupiter_autotrade.ResearchJob{}, err
	}
	usdc, err := market.Price(ctx, jupiter_autotrade.USDCMint)
	if err != nil {
		return jupiter_autotrade.ResearchJob{}, errors.New("USDC USD mark unavailable")
	}
	var mark jupiter.Price
	if wallet.NVDAx != 0 {
		xstock, err := rawXStockMark(ctx, market, config.AssetMint(), usdc, false)
		if err != nil {
			return jupiter_autotrade.ResearchJob{}, errors.New("a fresh USD mark for the held position is unavailable")
		}
		mark = xstock
	}
	return freezeWalletResearch(config, slot, wallet, reserved, usdc, mark)
}

func freezeWalletResearch(config jupiter_autotrade.ResearchConfig, slot time.Time, wallet jupiter_autotrade.Wallet,
	reserved uint64, usdc, mark jupiter.Price) (jupiter_autotrade.ResearchJob, error) {
	priceAsOf := usdc.ObservedAt
	if !mark.ObservedAt.IsZero() && mark.ObservedAt.Before(priceAsOf) {
		priceAsOf = mark.ObservedAt
	}
	now := time.Now().UTC()
	if !currentPrice(usdc, jupiter_autotrade.USDCMint, 6, wallet.SOLSlot, now) {
		return jupiter_autotrade.ResearchJob{}, errors.New("a fresh USDC USD mark is unavailable")
	}
	return jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
		Owner: wallet.Owner, SnapshotSHA256: wallet.SnapshotSHA256, Slot: slot, AsOf: now,
		MarkObservedAt: priceAsOf, USDC: wallet.USDC, ReservedUSDC: reserved, NVDAx: wallet.NVDAx,
		USDCUSD: usdc.USDPrice, MarkUSD: mark.USDPrice,
	})
}

func writeWalletResearchPortfolio(ctx context.Context, getenv func(string) string, output io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	policy, err := jupiter_signer_runtime.ReadOwnerPolicy(getenv)
	if err != nil || (getenv("TRADINGBOT_JUPITER_WALLET") != "" && getenv("TRADINGBOT_JUPITER_WALLET") != policy.Owner()) {
		return errors.New("research wallet needs its configured owner-signed policy")
	}
	config, err := readConfig(getenv(configEnv), policy.Owner())
	if err != nil {
		return err
	}
	dsn, err := secret_file.DatabaseURL(getenv, accountDBEnv)
	if err != nil {
		return err
	}
	accounts, err := jupiter_signing.OpenPostgresReservations(ctx, dsn, policy.Owner())
	if err != nil {
		return err
	}
	defer accounts.Close()
	rpcURL, err := secret_file.Value(getenv, rpcEnv)
	if err != nil {
		return err
	}
	chain, err := solana_balance.New(rpcURL, policy.Owner(), 0)
	if err != nil {
		return err
	}
	defer chain.CloseIdleConnections()
	snapshot, err := chain.Balances(ctx, true)
	if err != nil {
		return err
	}
	slot := jupiter_autotrade.XStocksResearchSlot(snapshot.ObservedAt)
	mints := config.portfolioMints()
	if len(mints) == 0 {
		mints = []string{jupiter_autotrade.NVDAxMint}
	}
	wallet, err := jupiter_autotrade.PortfolioWallet(snapshot, mints)
	if err != nil {
		return err
	}
	research, err := portfolioResearchConfig(config, wallet)
	if err != nil {
		return err
	}
	key, err := secret_file.Value(getenv, jupiter.APIKeyEnv)
	if err != nil || key == "" {
		return errors.New("Jupiter market data credentials unavailable")
	}
	market := jupiter.New(key)
	defer market.CloseIdleConnections()
	job, err := walletResearchJob(ctx, market, accounts, research, slot, wallet)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(job.Request.Portfolio)
}

func waitForResearch(ctx context.Context, source *jupiter_autotrade.ResearchSource,
	job jupiter_autotrade.ResearchJob) (jupiter_autotrade.ResearchPoll, error) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		result, err := source.Result(ctx, job, time.Now().UTC(), 12*time.Minute)
		if err != nil {
			status := "poll_failed"
			if ctx.Err() != nil {
				status = "research_interrupted"
			}
			return jupiter_autotrade.ResearchPoll{Status: status}, err
		}
		switch result.Status {
		case "completed":
			return result, nil
		case "queued", "leased":
			select {
			case <-ctx.Done():
				return jupiter_autotrade.ResearchPoll{Status: "research_interrupted"}, ctx.Err()
			case <-ticker.C:
			}
		default:
			return result, errors.New("scheduled research did not produce a usable result")
		}
	}
}

func currentPrice(price jupiter.Price, mint string, decimals uint8, slot uint64, now time.Time) bool {
	if price.Network != quotes.SolanaMainnet || price.Mint != mint || price.Decimals != decimals ||
		slot == 0 || price.BlockID == 0 || price.ObservedAt.After(now) || now.Sub(price.ObservedAt) > 15*time.Second {
		return false
	}
	if price.BlockID < slot {
		return slot-price.BlockID <= 300
	}
	// Jupiter's swap may be visible before the newest finalized wallet slot.
	return price.BlockID-slot <= 128
}
