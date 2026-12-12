package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	accounts *jupiter_signing.PostgresReservations, config jupiter_autotrade.ResearchConfig) jupiter_autotrade.Evaluate {
	return func(ctx context.Context, slot time.Time, wallet jupiter_autotrade.Wallet) (jupiter_autotrade.Signal, error) {
		job, err := walletResearchJob(ctx, market, accounts, config, slot, wallet)
		if err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		if err := source.Start(ctx, job); err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		return waitForResearch(ctx, source, job)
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
	xstock, err := rawXStockMark(ctx, market, config.AssetMint(), usdc, false)
	now := time.Now().UTC()
	if err != nil || !currentPrice(usdc, jupiter_autotrade.USDCMint, 6, wallet.SOLSlot, now) {
		return jupiter_autotrade.ResearchJob{}, errors.New("fresh USD marks for the wallet are unavailable")
	}
	priceAsOf := usdc.ObservedAt
	if xstock.ObservedAt.Before(priceAsOf) {
		priceAsOf = xstock.ObservedAt
	}
	return jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
		Owner: wallet.Owner, SnapshotSHA256: wallet.SnapshotSHA256, Slot: slot, AsOf: now,
		MarkObservedAt: priceAsOf, USDC: wallet.USDC, ReservedUSDC: reserved, NVDAx: wallet.NVDAx,
		USDCUSD: usdc.USDPrice, MarkUSD: xstock.USDPrice,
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
	slot := snapshot.ObservedAt.UTC().Truncate(time.Hour)
	mints := config.portfolioMints()
	if len(mints) == 0 {
		mints = []string{jupiter_autotrade.NVDAxMint}
	}
	wallet, err := jupiter_autotrade.SelectWallet(snapshot, mints, slot)
	if err != nil {
		return err
	}
	profile, err := config.profileForMint(wallet.AssetMint)
	if err != nil {
		return err
	}
	if err := readMarketReference(config.ArchiveRoot, config.MarketInputRef, &profile.Research); err != nil {
		return err
	}
	key, err := secret_file.Value(getenv, jupiter.APIKeyEnv)
	if err != nil || key == "" {
		return errors.New("Jupiter market data credentials unavailable")
	}
	market := jupiter.New(key)
	defer market.CloseIdleConnections()
	job, err := walletResearchJob(ctx, market, accounts, profile.Research, slot, wallet)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(job.Request.Portfolio)
}

func waitForResearch(ctx context.Context, source *jupiter_autotrade.ResearchSource,
	job jupiter_autotrade.ResearchJob) (jupiter_autotrade.Signal, error) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		result, err := source.Result(ctx, job, time.Now().UTC(), 12*time.Minute)
		if err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		switch result.Status {
		case "completed":
			if result.Signal == nil {
				return jupiter_autotrade.Signal{}, jupiter_autotrade.ErrActionUnsupported
			}
			return *result.Signal, nil
		case "queued", "leased":
			select {
			case <-ctx.Done():
				return jupiter_autotrade.Signal{}, ctx.Err()
			case <-ticker.C:
			}
		default:
			return jupiter_autotrade.Signal{}, errors.New("scheduled research did not produce a usable result")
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
