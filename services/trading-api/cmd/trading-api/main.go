package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"tradingbot/trading-api/internal/accounts_http"
	"tradingbot/trading-api/internal/jobs"
	"tradingbot/trading-api/internal/jobs_http"
	"tradingbot/trading-api/internal/operation_alert"
	"tradingbot/trading-api/internal/paper_check"
	"tradingbot/trading-api/internal/trading_api"
)

func main() {
	address := flag.String("listen", "127.0.0.1:8080", "HTTP address for the local trading API")
	maxResearchAge := flag.Duration("max-research-age", time.Hour, "maximum age of a research snapshot for validation, creation, or lease")
	allowLocal := flag.Bool("allow-unauthenticated-loopback", false, "allow the paper API without a token for local development on a numeric loopback listener")
	flag.Parse()
	if *maxResearchAge <= 0 {
		slog.Error("-max-research-age must be positive")
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *address, *maxResearchAge, *allowLocal, os.Getenv("TRADINGBOT_DATABASE_URL"),
		os.Getenv("TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256")); err != nil {
		slog.Error("trading API stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, address string, maxResearchAge time.Duration, allowLocal bool, dsn, identityRegistrySHA256 string) error {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("TRADINGBOT_ENV")))
	production := mode == "prod" || mode == "production"
	researchRoles, err := researchAccessFrom(os.Getenv, production)
	if err != nil {
		return err
	}
	var store *jobs.Store
	var paper trading_api.PaperAccountStore
	accountsURL := os.Getenv("TRADINGBOT_ACCOUNTS_URL")
	token, err := accounts_http.InternalToken()
	if err != nil {
		return err
	}
	paperCaller, err := paperAccessFrom(address, token, production, allowLocal, researchRoles)
	if err != nil {
		return err
	}
	dsn, err = databaseURL(dsn, os.Getenv("TRADINGBOT_DATABASE_PASSWORD_FILE"))
	if err != nil {
		return err
	}
	if accountsURL != "" {
		accountClient, err := accounts_http.NewClient(accountsURL, token)
		if err != nil {
			return err
		}
		defer accountClient.Close()
		paper = accountClient
	}
	if dsn != "" {
		startup, cancel := context.WithTimeout(ctx, time.Minute)
		store, err = jobs.Open(startup, dsn)
		cancel()
		if err != nil {
			return errors.New("research job storage startup failed; check database configuration and connectivity")
		}
		defer store.Close()
	}
	var handler http.Handler
	var paperRoutes trading_api.PaperAccountStore
	if paperCaller.local || paperCaller.hasToken {
		paperRoutes = paper
	}
	if store == nil {
		// A nil *jobs.Store would still be a non-nil interface in the handler.
		handler, err = trading_api.NewHandlerWithResearchIdentity(maxResearchAge, time.Now, nil, paperRoutes, identityRegistrySHA256)
	} else {
		handler, err = trading_api.NewHandlerWithResearchIdentity(maxResearchAge, time.Now, store, paperRoutes, identityRegistrySHA256)
	}
	if err != nil {
		return err
	}
	if researchRoles.enabled && store == nil {
		return errors.New("protected research jobs require durable storage")
	}
	mux := http.NewServeMux()
	mux.Handle("/", researchRoles.wrap(handler))
	jupiterReportToken, err := readCredential(os.Getenv, "TRADINGBOT_TELEGRAM_JUPITER_REPORT_TOKEN")
	if err != nil {
		return err
	}
	if jupiterReportToken != "" {
		digest := researchCredentialDigest(jupiterReportToken)
		if store == nil || !researchRoles.enabled || digest == researchRoles.scheduler || digest == researchRoles.worker {
			return errors.New("Jupiter reports require protected job storage and a distinct read-only credential")
		}
		report, err := trading_api.NewJupiterResearchReportHandler(jupiterReportToken, identityRegistrySHA256, store)
		if err != nil {
			return err
		}
		mux.Handle("GET "+trading_api.JupiterResearchReportPath+"{id}", report)
	}
	if paperRoutes != nil {
		mux.Handle(paperAPIPath, paperCaller.wrap(handler))
	}
	if store != nil && token != "" {
		internal, err := jobs_http.NewHandler(store, jobs_http.Config{
			Token: token, RegistrySHA256: identityRegistrySHA256, MaxResearchAge: maxResearchAge,
		})
		if err != nil {
			return err
		}
		mux.Handle(jobs_http.PathPrefix, internal)
		mux.Handle(paper_check.JobsPath, paper_check.NewJobsHandler(dsn, token))
	}
	reportAccount := os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_ACCOUNT_ID")
	watchlist := os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_WATCHLIST")
	if reportAccount != "" {
		if store == nil {
			return errors.New("Telegram research requires research job storage")
		}
		report, err := trading_api.NewPortfolioResearchHandler(reportAccount, identityRegistrySHA256,
			os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_ARCHIVE_ROOT"), store, paper)
		if err != nil {
			return err
		}
		seed, err := trading_api.ParsePortfolioResearchWatchlist(watchlist)
		if err != nil {
			return err
		}
		startup, cancel := context.WithTimeout(ctx, 5*time.Second)
		err = store.SeedPortfolioWatchlist(startup, reportAccount, seed)
		cancel()
		if err != nil {
			return errors.New("initialize portfolio research watchlist")
		}
		mux.Handle(trading_api.PortfolioResearchPath, report)
	}
	runPortfolioResearch, err := configurePortfolioRefresh(mux, reportAccount, identityRegistrySHA256, maxResearchAge, store, paper, production)
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	defer listener.Close()
	server := &http.Server{
		Handler:           trading_api.ObserveErrors(mux, operation_alert.Reporter("trading-api")),
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       30 * time.Second,
		MaxHeaderBytes:    8 * 1024,
	}
	slog.Info("trading API listening", "address", listener.Addr())
	if store != nil {
		reportWorker := operation_alert.Delivery("research-worker")
		reportAPI := operation_alert.Delivery("trading-api")
		if reportWorker != nil && reportAPI != nil {
			alertCtx, cancel := context.WithCancel(ctx)
			var alerts sync.WaitGroup
			defer func() {
				cancel()
				alerts.Wait()
			}()
			alerts.Go(func() {
				store.RunAttemptAlerts(alertCtx, func(ctx context.Context, code, reference string) bool {
					if code == jobs.LeaseExpiredCode {
						return reportAPI(ctx, code, reference)
					}
					return reportWorker(ctx, code, reference)
				})
			})
			alerts.Go(func() { store.RunJupiterResearchStarts(alertCtx, reportAPI) })
		}
	}
	if runPortfolioResearch != nil {
		researchCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		defer func() {
			cancel()
			<-done
		}()
		go func() {
			defer close(done)
			runPortfolioResearch(researchCtx)
		}()
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			return fmt.Errorf("shutdown: %w", err)
		}
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve: %w", err)
		}
		return nil
	}
}
