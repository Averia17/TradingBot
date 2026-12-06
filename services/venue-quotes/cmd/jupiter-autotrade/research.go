package main

import (
	"context"
	"errors"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/quotes"
)

func evaluate(source *jupiter_autotrade.ResearchSource, market *jupiter.Client,
	config jupiter_autotrade.ResearchConfig) jupiter_autotrade.Evaluate {
	return func(ctx context.Context, slot time.Time, wallet jupiter_autotrade.Wallet) (jupiter_autotrade.Signal, error) {
		usdc, err := market.Price(ctx, jupiter_autotrade.USDCMint)
		if err != nil {
			return jupiter_autotrade.Signal{}, errors.New("USDC USD mark unavailable")
		}
		nvda, err := rawXStockMark(ctx, market, config.AssetMint(), usdc, false)
		now := time.Now().UTC()
		if err != nil || !currentPrice(usdc, jupiter_autotrade.USDCMint, 6, wallet.SOLSlot, now) {
			return jupiter_autotrade.Signal{}, errors.New("fresh USD marks for the wallet are unavailable")
		}
		priceAsOf := usdc.ObservedAt
		if nvda.ObservedAt.Before(priceAsOf) {
			priceAsOf = nvda.ObservedAt
		}
		job, err := jupiter_autotrade.BuildResearchJob(config, jupiter_autotrade.ResearchSnapshot{
			Owner: wallet.Owner, SnapshotSHA256: wallet.SnapshotSHA256, Slot: slot, AsOf: now,
			MarkObservedAt: priceAsOf, USDC: wallet.USDC, NVDAx: wallet.NVDAx,
			USDCUSD: usdc.USDPrice, MarkUSD: nvda.USDPrice,
		})
		if err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		if err := source.Start(ctx, job); err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		return waitForResearch(ctx, source, job)
	}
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
