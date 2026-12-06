package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func main() {
	signals, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(signals, 30*time.Second)
	openChain := func(rpcURL, owner string) (*solana_balance.Client, error) {
		return solana_balance.New(rpcURL, owner, 0)
	}
	var err error
	switch {
	case len(os.Args) == 2 && os.Args[1] == "--sign-kms-auto":
		err = errors.New("AWS KMS automation is disabled")
	case len(os.Args) == 2 && os.Args[1] == "--sign-cdp-auto":
		err = jupiter_signer_runtime.RunCDPAutoSign(ctx, os.Stdin, os.Stdout, os.Getenv, openChain)
	case len(os.Args) == 2 && os.Args[1] == "--check-cdp-keys":
		err = jupiter_signer_runtime.CheckCDPKeys(ctx, os.Getenv)
		if err == nil {
			slog.Info("CDP wallet and approval signing checks passed")
		}
	case len(os.Args) == 2 && os.Args[1] == "--migrate-signer-budget":
		err = jupiter_signer_runtime.MigrateSignerBudget(ctx, os.Getenv)
	case len(os.Args) == 2 && (os.Args[1] == "--sign" || os.Args[1] == "--check"):
		err = errors.New("environment-based wallet signing is disabled")
	default:
		err = errors.New("usage: jupiter-signer --sign-cdp-auto | --check-cdp-keys | --migrate-signer-budget")
	}
	cancel()
	stop()
	if err != nil {
		slog.Error("Jupiter signer refused request", "error", err)
		if errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted) {
			os.Exit(jupiter_signing.AutomationBudgetExhaustedExitCode)
		}
		os.Exit(1)
	}
}
