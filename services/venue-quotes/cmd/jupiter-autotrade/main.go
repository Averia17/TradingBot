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
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	enableEnv        = "TRADINGBOT_JUPITER_AUTOTRADE_ENABLED"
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
	if len(args) != 1 {
		return usageError()
	}
	command := args[0]
	switch command {
	case "--health":
		return scheduleHealth()
	case "--tick", "--check", "--migrate", "--reconcile", "--serve":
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
		getenv("TRADINGBOT_JUPITER_LOCAL_VAULT_DIR") != "" {
		return errors.New("autotrade scheduler cannot receive wallet or approval signing configuration")
	}
	if command == "--tick" && getenv(enableEnv) != "true" {
		slog.Info("scheduled Jupiter trading disabled")
		return nil
	}
	if command == "--serve" && getenv(enableEnv) != "true" {
		return errors.New("scheduled Jupiter trading requires TRADINGBOT_JUPITER_AUTOTRADE_ENABLED=true")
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
	switch command {
	case "--migrate":
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return jupiter_autotrade.MigratePostgres(ctx, accountDSN)
	case "--reconcile":
		return reconcile(ctx, getenv, accountDSN, executionDSN)
	case "--serve":
		return serveSchedule(ctx, getenv, accountDSN, executionDSN)
	}
	return tickOnce(ctx, getenv, accountDSN, executionDSN, command == "--check")
}

func usageError() error {
	return errors.New("usage: jupiter-autotrade --serve | --health | --tick | --check | --migrate | --reconcile")
}

func tickOnce(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string, checkOnly bool) error {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Minute)
	defer cancel()
	return scheduled(ctx, getenv, accountDSN, executionDSN, checkOnly)
}

func scheduled(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string, checkOnly bool) error {
	policy, err := jupiter_signer_runtime.ReadOwnerPolicy(getenv)
	if err != nil || !policy.AllowsAutomation() {
		return errors.New("an active owner-signed automation policy is required")
	}
	if wallet := getenv("TRADINGBOT_JUPITER_WALLET"); wallet != "" && wallet != policy.Owner() {
		return errors.New("configured Jupiter wallet disagrees with the owner-signed policy")
	}
	config, err := readConfig(getenv(configEnv), policy.Owner())
	if err != nil {
		return err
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
	build, err := jupiter.NewBuildMarket(market, chain)
	if err != nil {
		return err
	}
	researchToken, err := secret_file.Value(getenv, researchTokenEnv)
	if err != nil {
		return err
	}
	if len(researchToken) != 64 {
		return errors.New("dedicated Trading API scheduler token is required")
	}
	source, err := jupiter_autotrade.NewResearchSource(config.ResearchURL, researchToken)
	if err != nil {
		return err
	}
	if err := source.CheckAccess(ctx); err != nil {
		return err
	}
	journal, err := jupiter_autotrade.OpenPostgres(ctx, accountDSN)
	if err != nil {
		return err
	}
	defer journal.Close()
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
	signer, err := configuredSigner(config, getenv(jupiter.EnvironmentEnv) == "prod")
	if err != nil {
		return err
	}
	sender, err := jupiter_execution.NewRPC(submissions, chain, policy.Owner(), policy.SHA256(), approval)
	if err != nil {
		return err
	}
	executor, err := jupiter_autotrade.NewExecution(policy, config.Buy, config.Sell, build, chain, accounts, signer, sender, approval, priceCostCheck(market, chain))
	if err != nil {
		return err
	}
	readWallet := func(ctx context.Context) (jupiter_autotrade.Wallet, error) {
		return jupiter_autotrade.ReadWallet(ctx, chain)
	}
	if checkOnly {
		if err := readMarketReference(config.Research.ArchiveRoot, config.MarketInputRef, &config.Research); err != nil {
			return err
		}
		if err := jupiter_autotrade.ValidateResearchConfig(config.Research, time.Now().UTC()); err != nil {
			return err
		}
		if err := signer.Check(ctx); err != nil {
			return err
		}
		wallet, err := readWallet(ctx)
		if err != nil || wallet.SOL == 0 || (wallet.USDC == 0 && wallet.NVDAx == 0) {
			return errors.New("the trading wallet needs finalized canonical accounts and funds")
		}
		slog.Info("autotrade local configuration and finalized wallet checked", "owner", wallet.Owner)
		return nil
	}
	evaluateWallet := func(ctx context.Context, slot time.Time, wallet jupiter_autotrade.Wallet) (jupiter_autotrade.Signal, error) {
		research := config.Research
		if err := readMarketReference(research.ArchiveRoot, config.MarketInputRef, &research); err != nil {
			return jupiter_autotrade.Signal{}, err
		}
		return evaluate(source, market, research)(ctx, slot, wallet)
	}
	runner, err := jupiter_autotrade.NewRunner(policy.Owner(), readWallet, evaluateWallet, journal, executor)
	if err != nil {
		return err
	}
	slot := time.Now().UTC().Truncate(time.Hour)
	status, err := runner.Tick(ctx, slot)
	slog.Info("scheduled Jupiter trading occurrence", "utc_slot", slot, "status", status)
	return err
}

func reconcile(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string) error {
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
	return err
}

func separateDatabases(accounts, submissions string) bool {
	a, aErr := pgxpool.ParseConfig(accounts)
	s, sErr := pgxpool.ParseConfig(submissions)
	return accounts != "" && submissions != "" && aErr == nil && sErr == nil &&
		a.ConnConfig.Database != "" && s.ConnConfig.Database != "" && a.ConnConfig.Database != s.ConnConfig.Database
}
