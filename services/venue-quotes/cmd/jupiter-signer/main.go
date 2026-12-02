package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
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
		err = jupiter_signer_runtime.RunKMSAutoSign(ctx, os.Stdin, os.Stdout, os.Getenv, openChain)
	case len(os.Args) == 2 && os.Args[1] == "--sign-local-auto":
		err = jupiter_signer_runtime.RunLocalAutoSign(ctx, os.Stdin, os.Stdout, os.Getenv, openChain)
	case len(os.Args) == 2 && os.Args[1] == "--serve-local-auto":
		err = jupiter_signer_runtime.ServeLocalAutoSign(signals, os.Getenv, openChain)
	case len(os.Args) == 2 && os.Args[1] == "--check-local-keys":
		err = jupiter_signer_runtime.CheckLocalKeys(ctx, os.Getenv)
		if err == nil {
			slog.Info("local signer key check passed")
		}
	case len(os.Args) == 5 && os.Args[1] == "--init-local-vault":
		err = jupiter_signer_runtime.InitLocalVault(os.Args[2], os.Args[3], os.Args[4])
	default:
		err = jupiter_signer_runtime.Run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Getenv, openChain)
	}
	cancel()
	stop()
	if err != nil {
		slog.Error("Jupiter signer refused request", "error", err)
		os.Exit(1)
	}
}
