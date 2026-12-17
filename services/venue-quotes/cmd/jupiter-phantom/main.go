// jupiter-phantom hosts one manually confirmed xStock round trip on loopback.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_phantom"
	"tradingbot/venue-quotes/internal/jupiter_route_inspection"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := start(ctx, os.Args[1:], os.Getenv); err != nil {
		slog.Error("Phantom flow stopped", "error", err)
		os.Exit(1)
	}
}

func start(ctx context.Context, args []string, getenv func(string) string) error {
	if err := solana_balance.ConfigureXStockRegistry(getenv); err != nil {
		return err
	}
	if len(args) == 0 {
		return run(ctx, getenv, false, false)
	}
	if args[0] == "--inspect-build-route" {
		return jupiter_route_inspection.Run(ctx, args[1:], getenv, os.Stdout)
	}
	if len(args) == 1 {
		switch args[0] {
		case "--manual-build":
			return run(ctx, getenv, true, false)
		case "--check-manual-build":
			return run(ctx, getenv, true, true)
		case "--preflight":
			owner := getenv("TRADINGBOT_JUPITER_WALLET")
			return serve(ctx, "", func(host string) (http.Handler, error) {
				return jupiter_phantom.NewPreflightHandler(owner, host)
			})
		}
	}
	return errors.New("usage: jupiter-phantom [--preflight|--manual-build|--check-manual-build|--inspect-build-route BUY|SELL RAW_AMOUNT [ASSET_MINT POOL [MAX_ACCOUNTS] [orca_whirlpool]]]")
}

func run(ctx context.Context, getenv func(string) string, directRPC, checkOnly bool) error {
	if getenv(jupiter_signing.WalletSeedEnv) != "" {
		return errors.New("Phantom mode must start without a wallet seed")
	}
	apiKey, err := jupiter.ReadAPIKey(getenv)
	if err != nil {
		return err
	}
	if apiKey == "" {
		return errors.New("TRADINGBOT_JUPITER_API_KEY is required for Jupiter Swap v2")
	}
	policy, err := jupiter_signer_runtime.ReadOwnerPolicy(getenv)
	if err != nil {
		return err
	}
	config, err := readConfig(getenv("TRADINGBOT_JUPITER_PHANTOM_CONFIG_PATH"))
	if err != nil {
		return err
	}
	transport := ""
	if directRPC {
		transport = jupiter.SolanaRPCTransport
	}
	if config.Buy.ExecutionTransport != transport || config.Sell.ExecutionTransport != transport {
		return errors.New("Phantom configuration does not match the selected execution transport")
	}
	chain, err := solana_balance.New(getenv("TRADINGBOT_SOLANA_RPC_URL"), policy.Owner(), 0)
	if err != nil {
		return errors.New("mainnet Solana RPC is not configured")
	}
	defer chain.CloseIdleConnections()
	jupiterClient := jupiter.New(apiKey)
	defer jupiterClient.CloseIdleConnections()
	var market jupiter_phantom.Market = jupiterClient
	if directRPC {
		if config.Buy.NVDAxCLMM == nil || config.Sell.NVDAxCLMM == nil {
			return errors.New("Phantom requires verified direct CLMM profiles")
		}
		market, err = jupiter.NewBuildMarkets(jupiterClient, chain, config.Buy.OutputMint,
			jupiter.BuildRoute{Pool: config.Buy.NVDAxCLMM.Pool, Venue: config.Buy.NVDAxCLMM.Venue, MaxAccounts: config.BuyMaxAccounts},
			jupiter.BuildRoute{Pool: config.Sell.NVDAxCLMM.Pool, Venue: config.Sell.NVDAxCLMM.Venue, MaxAccounts: config.SellMaxAccounts})
		if err != nil {
			return err
		}
	}
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if checkOnly {
		if err := jupiter_phantom.CheckManualBuild(startup, market, chain, policy, config); err != nil {
			return err
		}
		slog.Info("Both unsigned routes passed checks", "transport", transport)
		return nil
	}
	accountDSN, err := jupiter.ReadLocalSetting(getenv, "TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL")
	if err != nil {
		return err
	}
	submissionDSN, err := jupiter.ReadLocalSetting(getenv, "TRADINGBOT_JUPITER_SUBMISSION_DATABASE_URL")
	if err != nil {
		return err
	}
	accounts, err := jupiter_signing.OpenPostgresReservations(startup, accountDSN, policy.Owner())
	if err != nil {
		return errors.New("wallet reservation database unavailable")
	}
	defer accounts.Close()
	runs, err := jupiter_phantom.OpenPostgres(startup, accountDSN, policy.Owner())
	if err != nil {
		return errors.New("Phantom run journal unavailable")
	}
	defer runs.Close()
	submissions, err := jupiter_execution.OpenPostgres(startup, submissionDSN)
	if err != nil {
		return errors.New("swap submission journal unavailable")
	}
	defer submissions.Close()
	approval, err := jupiter_execution.DecodeApprovalPublicKey(getenv(jupiter_signing.ApprovalPublicKeyEnv))
	if err != nil {
		return errors.New("swap approval public key unavailable")
	}
	var executor *jupiter_execution.Service
	if directRPC {
		executor, err = jupiter_execution.NewRPC(submissions, chain, policy.Owner(), policy.SHA256(), approval)
	} else {
		executor, err = jupiter_execution.New(submissions, jupiterClient, chain, policy.Owner(), policy.SHA256(), approval)
	}
	if err != nil {
		return err
	}
	signer, err := jupiter_signing.NewExternalFromEnv(chain, accounts, policy)
	if err != nil {
		return err
	}
	runner, err := jupiter_phantom.NewRunner(startup, runs, accounts, market, chain, executor, signer, config, policy)
	if err != nil {
		return err
	}
	if _, err := chain.Balances(startup, true); err != nil {
		return errors.New("could not read finalized Phantom balances")
	}
	cancel()
	origin := getenv("TRADINGBOT_JUPITER_PHANTOM_REVIEW_ORIGIN")
	passwordDigest := getenv("TRADINGBOT_JUPITER_PHANTOM_REVIEW_PASSWORD_SHA256")
	return serve(ctx, getenv("TRADINGBOT_JUPITER_PHANTOM_LISTEN"), func(host string) (http.Handler, error) {
		if origin != "" || passwordDigest != "" {
			return jupiter_phantom.NewPrivateReviewHandler(runner, host, origin, passwordDigest)
		}
		return jupiter_phantom.NewHandler(runner, host)
	})
}

func serve(ctx context.Context, address string, page func(string) (http.Handler, error)) error {
	if address == "" {
		address = "127.0.0.1:0"
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil || host != "127.0.0.1" {
		return errors.New("Phantom requires a numeric IPv4 loopback listener")
	}
	listener, err := net.Listen("tcp4", address)
	if err != nil {
		return err
	}
	defer listener.Close()
	handler, err := page(listener.Addr().String())
	if err != nil {
		return err
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 5 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10}
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(done)
		shutdown, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	})
	slog.Info("Open Phantom page", "url", "http://"+listener.Addr().String())
	err = server.Serve(listener)
	if !stop() {
		<-done
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func readConfig(path string) (jupiter_phantom.Config, error) {
	const maxConfigSize = 32 << 10
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxConfigSize {
		return jupiter_phantom.Config{}, errors.New("missing or invalid Phantom route configuration")
	}
	file, err := os.Open(path)
	if err != nil {
		return jupiter_phantom.Config{}, errors.New("could not open Phantom route configuration")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxConfigSize+1))
	if err != nil || len(raw) > maxConfigSize {
		return jupiter_phantom.Config{}, errors.New("could not read Phantom route configuration")
	}
	var config jupiter_phantom.Config
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&config) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return jupiter_phantom.Config{}, errors.New("invalid Phantom route configuration JSON")
	}
	return config, nil
}
