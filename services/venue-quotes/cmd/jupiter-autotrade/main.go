// jupiter-autotrade executes and reconciles scheduled UTC occurrences.
package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_route_inspection"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	configEnv        = "TRADINGBOT_JUPITER_AUTOTRADE_CONFIG"
	accountDBEnv     = "TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL"
	executionDBEnv   = "TRADINGBOT_JUPITER_SUBMISSION_DATABASE_URL"
	rpcEnv           = "TRADINGBOT_SOLANA_RPC_URL"
	researchTokenEnv = "TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Getenv); err != nil {
		slog.Error("scheduled Jupiter trading stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, getenv func(string) string) error {
	if err := solana_balance.ConfigureXStockRegistry(getenv); err != nil {
		return err
	}
	if len(args) == 1 && args[0] == "--watchlist-access" {
		return writeWatchlistAccess(getenv, os.Stdout)
	}
	if len(args) == 1 && args[0] == "--prepare-mint-policy" {
		return writeMintPolicyDraft(ctx, getenv, os.Stdout)
	}
	if len(args) == 2 && args[0] == "--follow-up-shadow" {
		return writeFollowUpShadow(ctx, getenv, os.Stdout, args[1])
	}
	if len(args) > 0 && (args[0] == "--shadow-observations" || args[0] == "--shadow-summary" || args[0] == "--execution-audit") {
		if len(args) > 2 {
			return usageError()
		}
		var before *time.Time
		if len(args) == 2 {
			instant, err := time.Parse(time.RFC3339, args[1])
			if err != nil {
				return errors.New("report cursor must be an RFC3339 timestamp")
			}
			before = &instant
		}
		if args[0] == "--execution-audit" {
			return writeExecutionAudit(ctx, getenv, os.Stdout, before)
		}
		return writeShadowObservations(ctx, getenv, os.Stdout, before, args[0] == "--shadow-summary")
	}
	if len(args) > 0 && args[0] == "--inspect-build-route" {
		if len(args) < 5 || len(args) > 8 {
			return usageError()
		}
		return jupiter_route_inspection.Run(ctx, args[1:], getenv, os.Stdout)
	}
	if len(args) != 1 {
		return usageError()
	}
	command := args[0]
	switch command {
	case "--health":
		return scheduleHealth(ctx, getenv)
	case "--serve-signer-health":
		if getenv(jupiter.EnvironmentEnv) != "prod" {
			return errors.New("Coinbase signer readiness requires TRADINGBOT_ENV=prod")
		}
		return serveSignerHealth(ctx, getenv)
	case "--tick", "--check", "--migrate", "--reconcile", "--serve", "--research-portfolio":
	default:
		return usageError()
	}
	development, err := jupiter.DevelopmentMode(getenv)
	if err != nil {
		return err
	}
	if development {
		if command == "--tick" || command == "--serve" {
			slog.Info("scheduled Jupiter trading skipped in development")
			return nil
		}
		return errors.New("live Jupiter operations are disabled in development")
	}
	if getenv(jupiter_signing.WalletSeedEnv) != "" || getenv(jupiter_signing.ApprovalSeedEnv) != "" ||
		getenv("TRADINGBOT_JUPITER_WALLET_KMS_KEY_ARN") != "" || getenv("TRADINGBOT_JUPITER_APPROVAL_KMS_KEY_ARN") != "" ||
		jupiter_signer_runtime.HasCDPCredentials(getenv) {
		return errors.New("autotrade scheduler cannot receive wallet or approval signing configuration")
	}
	if command == "--research-portfolio" {
		if getenv(jupiter.EnvironmentEnv) != "prod" {
			return errors.New("wallet research requires TRADINGBOT_ENV=prod")
		}
		return writeWalletResearchPortfolio(ctx, getenv, os.Stdout)
	}
	defaults, err := jupiter_autotrade.InitialTradeMode(getenv)
	if err != nil {
		return err
	}
	if command == "--tick" && !defaults.Manual && !defaults.Live &&
		getenv(accountDBEnv) == "" && getenv(accountDBEnv+"_FILE") == "" {
		slog.Info("scheduled Jupiter trading disabled")
		return nil
	}
	if command != "--migrate" && getenv(jupiter.EnvironmentEnv) != "prod" {
		return errors.New("Jupiter wallet operations require TRADINGBOT_ENV=prod")
	}
	accountDSN, err := secret_file.DatabaseURL(getenv, accountDBEnv)
	if err != nil {
		return err
	}
	executionDSN, err := secret_file.DatabaseURL(getenv, executionDBEnv)
	if err != nil {
		return err
	}
	if !separateDatabases(accountDSN, executionDSN) {
		return errors.New("separate live reservation and submission databases are required")
	}
	report := alertReporter(func(context.Context, string, string) {})
	if command != "--migrate" && command != "--check" {
		report, err = loadAlertReporter(getenv)
		if err != nil {
			// A notification configuration error must not disable reconciliation.
			slog.Error("operations alert reporter unavailable", "error", err)
			report = func(context.Context, string, string) {}
		}
	}
	switch command {
	case "--migrate":
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return jupiter_autotrade.MigratePostgres(ctx, accountDSN)
	case "--reconcile":
		return reconcile(ctx, getenv, accountDSN, executionDSN, report)
	case "--serve":
		return serveSchedule(ctx, getenv, accountDSN, executionDSN, report)
	}
	err = tickOnce(ctx, getenv, accountDSN, executionDSN, command == "--check", report)
	if err != nil && command == "--tick" {
		report(ctx, "tick_failed", alertSlot(time.Now()))
	}
	return err
}

func usageError() error {
	return errors.New("usage: jupiter-autotrade --serve | --health | --serve-signer-health | --tick | --check | --migrate | --reconcile | --research-portfolio | --watchlist-access | --prepare-mint-policy | --follow-up-shadow JOB_ID | --shadow-observations [BEFORE_UTC] | --shadow-summary [BEFORE_UTC] | --execution-audit [BEFORE_UTC] | --inspect-build-route [--exact-price] BUY|SELL RAW_AMOUNT ASSET_MINT POOL [MAX_ACCOUNTS] [orca_whirlpool]")
}

func tickOnce(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string, checkOnly bool, report alertReporter) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()
	return scheduled(ctx, getenv, accountDSN, executionDSN, checkOnly, nil, nil, report)
}

func scheduled(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string, checkOnly bool, approved *jupiter_autotrade.Review, manual *manualBuyAttempt, report alertReporter) error {
	if !checkOnly && !jupiter_autotrade.XStocksResearchOpen(time.Now()) {
		slog.Info("scheduled Jupiter research skipped", "status", "market_closed")
		return nil
	}
	policy, err := jupiter_signer_runtime.ReadOwnerPolicy(getenv)
	if err != nil || !policy.AllowsAutomation() {
		return errors.New("an active owner-signed automation policy is required")
	}
	if wallet := getenv("TRADINGBOT_JUPITER_WALLET"); wallet != "" && wallet != policy.Owner() {
		return errors.New("configured Jupiter wallet disagrees with the owner-signed policy")
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, accountDSN)
	if err != nil {
		return err
	}
	defer journal.Close()
	var control *jupiter_autotrade.Control
	if !checkOnly {
		control, err = openTradeControl(ctx, journal, getenv, policy.Owner())
		if err != nil {
			return err
		}
		mode, err := control.Mode(ctx)
		if err != nil {
			return err
		}
		if manual != nil && (!mode.Manual || mode.Revision != manual.buy.Revision) {
			manual.status = jupiter_autotrade.ManualBuyBlocked
			return nil
		}
		if !mode.Manual && (!mode.Live || approved != nil) {
			return reconcile(ctx, getenv, accountDSN, executionDSN, report)
		}
	}
	config, err := readConfig(getenv(configEnv), policy.Owner())
	if err != nil {
		return err
	}
	if config.SchemaVersion == "2" {
		for _, profile := range config.Profiles {
			if !policy.AllowsAutomationRoute(profile.Buy) || !policy.AllowsAutomationRoute(profile.Sell) {
				return errors.New("an asset does not have two routes authorized by the owner policy")
			}
		}
	}
	apiKey, err := secret_file.Value(getenv, jupiter.APIKeyEnv)
	if err != nil {
		return err
	}
	if apiKey == "" {
		return errors.New("Jupiter API key is required")
	}
	rpcURL, err := secret_file.Value(getenv, rpcEnv)
	if err != nil {
		return err
	}
	chain, err := solana_balance.New(rpcURL, policy.Owner(), 0)
	if err != nil {
		return errors.New("mainnet Solana RPC is not configured")
	}
	defer chain.CloseIdleConnections()
	market := jupiter.New(apiKey)
	defer market.CloseIdleConnections()
	researchToken, err := secret_file.Value(getenv, researchTokenEnv)
	if err != nil {
		return err
	}
	if len(researchToken) != 64 {
		return errors.New("dedicated Trading API scheduler token is required")
	}
	source, err := configuredResearchSource(config, getenv, researchToken)
	if err != nil {
		return err
	}
	defer source.CloseIdleConnections()
	if approved == nil && manual == nil {
		if err := source.CheckAccess(ctx); err != nil {
			return err
		}
	}
	accounts, err := jupiter_signing.OpenPostgresReservations(ctx, accountDSN, policy.Owner())
	if err != nil {
		return errors.New("reservation database unavailable")
	}
	defer accounts.Close()
	submissions, err := jupiter_execution.OpenPostgres(ctx, executionDSN)
	if err != nil {
		return errors.New("submission database unavailable")
	}
	defer submissions.Close()
	approval, err := jupiter_execution.DecodeApprovalPublicKey(getenv(jupiter_signing.ApprovalPublicKeyEnv))
	if err != nil {
		return errors.New("signer approval public key unavailable")
	}
	signer, err := configuredSigner(config)
	if err != nil {
		return err
	}
	sender, err := jupiter_execution.NewRPC(submissions, chain, policy.Owner(), policy.SHA256(), approval)
	if err != nil {
		return err
	}
	slot := jupiter_autotrade.XStocksResearchSlot(time.Now())
	if approved != nil {
		slot = approved.Trade.Slot
	}
	scope := config.portfolioMints()
	selector := func(ctx context.Context, fresh bool) (jupiter_autotrade.Wallet, error) {
		snapshot, err := chain.Balances(ctx, fresh)
		if err != nil {
			return jupiter_autotrade.Wallet{}, err
		}
		return jupiter_autotrade.PortfolioWallet(snapshot, scope)
	}
	if checkOnly {
		if err := signer.Check(ctx); err != nil {
			return err
		}
		snapshot, err := chain.Balances(ctx, true)
		if err != nil {
			return errors.New("Solana RPC could not read finalized trading wallet balances")
		}
		wallet, err := jupiter_autotrade.PortfolioWallet(snapshot, scope)
		if err != nil {
			return errors.New("the trading wallet needs finalized canonical accounts")
		}
		if wallet.SOL == 0 || (wallet.USDC == 0 && wallet.NVDAx == 0) {
			return errors.New("the trading wallet needs SOL and an available trading balance")
		}
		research, err := portfolioResearchConfig(config, wallet)
		if err != nil {
			return err
		}
		if err := jupiter_autotrade.ValidateResearchConfig(research, time.Now().UTC()); err != nil {
			return err
		}
		slog.Info("autotrade local configuration and finalized wallet checked", "owner", wallet.Owner)
		return nil
	}
	attempt, pending, err := journal.Pending(ctx, policy.Owner())
	if err != nil {
		return err
	}
	if pending {
		if manual != nil {
			manual.status = jupiter_autotrade.ManualBuyBlocked
			return nil
		}
		reconciler, err := jupiter_autotrade.NewSettlementReconciler(policy.Owner(), chain, accounts, sender)
		if err != nil {
			return err
		}
		status, err := jupiter_autotrade.ReconcileAttempt(ctx, journal, reconciler.Reconcile, attempt)
		if status == jupiter_autotrade.OutcomeFailed {
			report(ctx, "execution_failed", attempt.IntentID)
		}
		return err
	}
	wallet, err := selector(ctx, true)
	if errors.Is(err, jupiter_autotrade.ErrWalletNotReady) {
		slog.Info("scheduled Jupiter trading occurrence", "utc_slot", slot, "status", "unfunded_or_uninitialized")
		report(ctx, "wallet_unfunded_or_uninitialized", alertSlot(slot))
		return nil
	}
	if err != nil {
		return err
	}
	executor := portfolioExecution{executions: make(map[string]*jupiter_autotrade.Execution, len(config.Profiles))}
	for _, routeProfile := range config.Profiles {
		build, err := buildForAsset(market, chain, routeProfile)
		if err != nil {
			return err
		}
		execution, err := jupiter_autotrade.NewExecution(policy, routeProfile.Buy, routeProfile.Sell, build,
			chain, accounts, signer, sender, approval, priceCostCheck(market, chain), scope...)
		if err != nil {
			return err
		}
		executor.executions[routeProfile.Research.AssetMint()] = execution
		if executor.Execution == nil {
			// Submission and reconciliation share the same owner and journals for every route.
			executor.Execution = execution
		}
	}
	firstRead := true
	readWallet := func(ctx context.Context) (jupiter_autotrade.Wallet, error) {
		// Reuse the slot's snapshot while the adapter still considers it fresh.
		// The post-research check always fetches current on-chain balances.
		fresh, err := selector(ctx, !firstRead)
		firstRead = false
		if err == nil && fresh.AssetMint != wallet.AssetMint {
			return jupiter_autotrade.Wallet{}, jupiter_autotrade.ErrWalletNotReady
		}
		return fresh, err
	}
	if manual != nil {
		return manual.stage(ctx, config, wallet, control, executor)
	}
	observe, closeObserver := newShadowObserver(journal, config, getenv, market, chain)
	defer closeObserver()
	earlyAmount, err := earlyShadowAmount(getenv)
	if err != nil {
		return err
	}
	var completedJob jupiter_autotrade.ResearchJob
	var completedResult jupiter_autotrade.ResearchPoll
	captureResult := func(job jupiter_autotrade.ResearchJob, result jupiter_autotrade.ResearchPoll) {
		completedJob, completedResult = job, result
	}
	evaluateWallet := func(ctx context.Context, slot time.Time, wallet jupiter_autotrade.Wallet) (jupiter_autotrade.Signal, error) {
		research, err := portfolioResearchConfig(config, wallet)
		if err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		return evaluate(source, market, accounts, research, observe, captureResult)(ctx, slot, wallet)
	}
	runner, err := jupiter_autotrade.NewRunner(policy.Owner(), readWallet, evaluateWallet, journal, executor)
	if err != nil {
		return err
	}
	runner.ReportFailures(report)
	if config.SchemaVersion == "1" {
		runner.EnablePositionReviews(journal, submissions)
	}
	if err := runner.EnableControl(control); err != nil {
		return err
	}
	if approved != nil {
		status, err := runner.DispatchApproved(ctx, approved.ID)
		if errors.Is(err, jupiter_autotrade.ErrReviewUnavailable) || errors.Is(err, jupiter_autotrade.ErrStoreConflict) {
			return nil
		}
		slog.Info("owner-approved Jupiter occurrence", "utc_slot", slot, "status", status)
		return err
	}
	status, err := runner.Tick(ctx, slot)
	if completedJob.ID != "" {
		noticeStatus := status
		if err != nil && status == "awaiting_approval" {
			noticeStatus = "review_unconfirmed"
		}
		write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		scheduleErr := journal.ScheduleResearchFollowUps(write, completedJob, completedResult, jupiter_autotrade.ResearchNoticeOptions{
			WatchEarly:  earlyAmount != "" && jupiter_autotrade.RegularEquitySessionOpen(completedResult.CompletedAt),
			TradeStatus: noticeStatus,
		})
		cancel()
		if scheduleErr != nil {
			slog.Error("cannot schedule Jupiter research follow-ups or brief", "job_id", completedJob.ID, "error", scheduleErr)
		}
	}
	slog.Info("scheduled Jupiter trading occurrence", "utc_slot", slot, "status", status)
	if err != nil && status != "pending" || status == "unfunded_or_uninitialized" || status == "action_unsupported" {
		report(ctx, status, alertSlot(slot))
	}
	return err
}

func openTradeControl(ctx context.Context, journal *jupiter_autotrade.Postgres, getenv func(string) string, owner string) (*jupiter_autotrade.Control, error) {
	mode, err := jupiter_autotrade.InitialTradeMode(getenv)
	if err != nil {
		return nil, err
	}
	return journal.OpenControl(ctx, owner, mode)
}

func reconcile(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string, report alertReporter) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	config, err := readConfig(getenv(configEnv), "")
	if err != nil {
		return err
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, accountDSN)
	if err != nil {
		return err
	}
	defer journal.Close()
	attempt, pending, err := journal.Pending(ctx, config.Owner)
	if err != nil || !pending {
		return err
	}
	if attempt.Signature == "" {
		slog.Warn("autotrade pending without a confirmed signature", "intent_id", attempt.IntentID)
		report(ctx, "submission_unknown", attempt.IntentID)
		return nil
	}
	rpcURL, err := secret_file.Value(getenv, rpcEnv)
	if err != nil {
		return err
	}
	chain, err := solana_balance.New(rpcURL, config.Owner, 0)
	if err != nil {
		return errors.New("mainnet Solana RPC is not configured")
	}
	defer chain.CloseIdleConnections()
	accounts, err := jupiter_signing.OpenPostgresReservations(ctx, accountDSN, config.Owner)
	if err != nil {
		return errors.New("reservation database unavailable")
	}
	defer accounts.Close()
	submissions, err := jupiter_execution.OpenPostgres(ctx, executionDSN)
	if err != nil {
		return errors.New("submission database unavailable")
	}
	defer submissions.Close()
	reader, err := jupiter_execution.NewSettlementReader(submissions, chain, config.Owner)
	if err != nil {
		return err
	}
	settlements, err := jupiter_autotrade.NewSettlementReconciler(config.Owner, chain, accounts, reader)
	if err != nil {
		return err
	}
	status, err := jupiter_autotrade.ReconcileAttempt(ctx, journal, settlements.Reconcile, attempt)
	slog.Info("autotrade reconciliation", "intent_id", attempt.IntentID, "status", status)
	if status == jupiter_autotrade.OutcomeFailed {
		report(ctx, "execution_failed", attempt.IntentID)
	}
	return err
}

func separateDatabases(accounts, submissions string) bool {
	a, aErr := pgxpool.ParseConfig(accounts)
	s, sErr := pgxpool.ParseConfig(submissions)
	return accounts != "" && submissions != "" && aErr == nil && sErr == nil &&
		a.ConnConfig.Database != "" && s.ConnConfig.Database != "" && a.ConnConfig.Database != s.ConnConfig.Database
}
