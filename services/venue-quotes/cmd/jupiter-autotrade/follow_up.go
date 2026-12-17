package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const earlyShadowUSDCRawEnv = "TRADINGBOT_JUPITER_EARLY_HOLD_SHADOW_USDC_RAW"

func writeFollowUpShadow(ctx context.Context, getenv func(string) string, output io.Writer, jobID string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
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
	observation, err := journal.FollowUpShadowQuotes(ctx, config.Owner, jobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return errors.New("no early HOLD shadow quotes for this research job")
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(observation)
}

func earlyShadowAmount(getenv func(string) string) (string, error) {
	amount, err := jupiter_autotrade.ShadowProbeAmount(getenv(earlyShadowUSDCRawEnv))
	if err != nil || (amount != "" && getenv(followUpCaptureURLEnv) == "") {
		return "", errors.New("early HOLD observation requires a valid shadow amount and market capture origin")
	}
	return amount, nil
}

func serveResearchFollowUps(ctx context.Context, getenv func(string) string, accountDSN string) error {
	earlyAmount, err := earlyShadowAmount(getenv)
	if err != nil {
		return err
	}
	policy, err := jupiter_signer_runtime.ReadOwnerPolicy(getenv)
	if err != nil {
		return err
	}
	config, err := readConfig(getenv(configEnv), policy.Owner())
	if err != nil {
		return err
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, accountDSN)
	if err != nil {
		return err
	}
	defer journal.Close()
	control, err := openTradeControl(ctx, journal, getenv, policy.Owner())
	if err != nil {
		return err
	}
	accounts, err := jupiter_signing.OpenPostgresReservations(ctx, accountDSN, policy.Owner())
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
	key, err := secret_file.Value(getenv, jupiter.APIKeyEnv)
	if err != nil || key == "" {
		return errors.New("Jupiter follow-up market key unavailable")
	}
	market := jupiter.New(key)
	defer market.CloseIdleConnections()
	token, err := secret_file.Value(getenv, researchTokenEnv)
	if err != nil {
		return err
	}
	source, err := configuredResearchSource(config, getenv, token)
	if err != nil {
		return err
	}
	defer source.CloseIdleConnections()
	if err := source.CheckAccess(ctx); err != nil {
		return err
	}
	capture, err := newFollowUpCapture(getenv(followUpCaptureURLEnv), token)
	if err != nil {
		return err
	}
	if capture != nil {
		defer capture.client.CloseIdleConnections()
		if err := capture.checkAccess(ctx); err != nil {
			slog.Warn("follow-up market capture preflight failed", "error", err)
		}
	}
	publish, publishErr := loadOperationReporter(getenv)
	notify := func(ctx context.Context, jobID, brief string) error {
		if publishErr != nil {
			return publishErr
		}
		return publish(ctx, "research_follow_ups", jobID, brief)
	}
	prepare := func(ctx context.Context, task jupiter_autotrade.FollowUpTask) (*jupiter_autotrade.ResearchJob, error) {
		if task.Owner != policy.Owner() || !jupiter_autotrade.XStocksResearchOpen(time.Now()) {
			return nil, jupiter_autotrade.ErrFollowUpObsolete
		}
		mode, err := control.Mode(ctx)
		if err != nil {
			return nil, err
		}
		if !mode.Manual && !mode.Live {
			return nil, jupiter_autotrade.ErrFollowUpObsolete
		}
		return prepareSingleSymbolResearch(ctx, config, task, market, chain, accounts, capture)
	}
	start := func(ctx context.Context, job jupiter_autotrade.ResearchJob) error {
		mode, err := control.Mode(ctx)
		if err != nil {
			return err
		}
		if !mode.Manual && !mode.Live {
			return jupiter_autotrade.ErrFollowUpObsolete
		}
		return source.Start(ctx, job)
	}
	return journal.RunResearchFollowUps(ctx, prepare, start, notify, jupiter_autotrade.FollowUpResultObserver{
		Read: source.FollowUpResult, Market: market, EarlyShadowUSDC: earlyAmount,
	})
}

func prepareSingleSymbolResearch(ctx context.Context, config settings, task jupiter_autotrade.FollowUpTask,
	market *jupiter.Client, chain *solana_balance.Client, accounts *jupiter_signing.PostgresReservations,
	capture *followUpCapture,
) (*jupiter_autotrade.ResearchJob, error) {
	profile, err := config.profileForMint(task.Mint)
	if err != nil || profile.Research.SecurityID != task.SecurityID {
		return nil, jupiter_autotrade.ErrFollowUpObsolete
	}
	research := profile.Research
	if err := readMarketReference(research.ArchiveRoot, config.MarketInputRef, &research); err != nil {
		return nil, err
	}
	research, err = bindPortfolioScope(research, []assetProfile{profile}, true)
	if err != nil {
		return nil, jupiter_autotrade.ErrFollowUpObsolete
	}
	var event *jupiter_autotrade.FollowUpArchiveEvent
	switch source := task.Plan.TriggerSource(); source {
	case "session_close", "sec_earnings", jupiter_autotrade.IntradayBreakout:
		if task.Parent == nil {
			return nil, jupiter_autotrade.ErrFollowUpObsolete
		}
		now := time.Now().UTC()
		if source == jupiter_autotrade.IntradayBreakout && !jupiter_autotrade.RegularEquitySessionOpen(now) {
			return nil, jupiter_autotrade.ErrFollowUpObsolete
		}
		if source != jupiter_autotrade.IntradayBreakout {
			event, err = jupiter_autotrade.FindFollowUpArchiveEvent(research, source, task.Parent.AsOf, now)
		}
		if err == nil && event == nil && (source != "session_close" || jupiter_autotrade.RegularCloseSince(task.Parent.AsOf, now)) {
			pin, refreshErr := capture.refresh(ctx, task, research.DataManifest)
			if refreshErr != nil {
				return nil, refreshErr
			}
			if pin != nil {
				research.DataManifest = *pin
				event, err = jupiter_autotrade.FindFollowUpArchiveEvent(research, source, task.Parent.AsOf, time.Now().UTC())
			}
		}
		if err != nil || event == nil {
			return nil, err
		}
		if source == "session_close" {
			price, ok := new(big.Rat).SetString(event.PriceUSD)
			if !ok || !task.Plan.Matches(price) {
				return nil, nil
			}
		}
	}
	scale, err := chain.XStockMint(ctx, task.Mint)
	if err != nil {
		return nil, err
	}
	multiplier, ok := new(big.Rat).SetString(scale.Scale.EffectiveMultiplier)
	if !ok || multiplier.Sign() <= 0 {
		return nil, errors.New("Jupiter follow-up is missing a valid xStock multiplier")
	}
	usdc, err := market.Price(ctx, jupiter_autotrade.USDCMint)
	if err != nil {
		return nil, err
	}
	mark, err := rawXStockMark(ctx, market, task.Mint, usdc, false)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if !currentPrice(usdc, jupiter_autotrade.USDCMint, 6, scale.ContextSlot, now) ||
		scale.ObservedAt.After(now) || now.Sub(scale.ObservedAt) > 15*time.Second {
		return nil, errors.New("Jupiter follow-up price or multiplier is stale")
	}
	rawPrice, ok := new(big.Rat).SetString(mark.USDPrice)
	if !ok {
		return nil, errors.New("Jupiter follow-up price is invalid")
	}
	displayPrice := new(big.Rat).Quo(rawPrice, multiplier)
	if event == nil && !task.Plan.Matches(displayPrice) {
		return nil, nil
	}
	// Wallet state is needed only on a matching price or a timed check.
	snapshot, err := chain.Balances(ctx, true)
	if err != nil {
		return nil, err
	}
	wallet, err := jupiter_autotrade.PortfolioWallet(snapshot, config.portfolioMints())
	if err != nil {
		return nil, err
	}
	if (wallet.NVDAx != 0 && (wallet.AssetMint != task.Mint || task.Plan.TriggerSource() == jupiter_autotrade.IntradayBreakout)) ||
		(task.RequireHeld && wallet.NVDAx == 0) {
		return nil, jupiter_autotrade.ErrFollowUpObsolete
	}
	wallet.SnapshotSHA256 = wallet.AssetSnapshotSHA256(task.Mint)
	reserved, err := accounts.ReservedSPLInput(ctx, jupiter_autotrade.USDCMint)
	if err != nil {
		return nil, err
	}
	job, err := freezeWalletResearch(research, now.Truncate(time.Second), wallet, reserved, usdc, mark)
	if err != nil {
		return nil, err
	}
	job, err = job.ForFollowUp(jupiter_autotrade.FollowUpObservation{
		ParentJobID: task.ParentJobID, ExpiresAt: task.ExpiresAt, ObservedAt: mark.ObservedAt.UTC().Truncate(time.Microsecond),
		ObservedPriceUSD: displayPrice.FloatString(8), Trigger: task.Plan,
		ParentDecision: task.Parent, ArchiveEvent: event,
	})
	if err != nil {
		return nil, err
	}
	return &job, nil
}
