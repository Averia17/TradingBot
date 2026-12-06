package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"tradingbot/trading-api/internal/jobs"
	"tradingbot/trading-api/internal/paper_workflow"
	"tradingbot/trading-api/internal/trading_api"
)

func configurePortfolioRefresh(mux *http.ServeMux, accountID, registrySHA string, maxAge time.Duration,
	store *jobs.Store, paper trading_api.PaperAccountStore) (func(context.Context), error) {
	interval, err := portfolioRefreshInterval(os.Getenv(portfolioRefreshIntervalEnv))
	if err != nil {
		return nil, err
	}
	token, err := portfolioRefreshToken()
	if err != nil || (token == "" && interval == 0) {
		return nil, err
	}
	ledger, ok := paper.(paper_workflow.EntryLedger)
	if accountID == "" || store == nil || !ok {
		return nil, errors.New("portfolio research refresh requires the configured PAPER account, Accounts and jobs storage")
	}
	inputRef := os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_INPUT_REF")
	registryRef := os.Getenv("TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF")
	preparer, err := paper_workflow.NewInteractiveResearch(os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_ARCHIVE_ROOT"),
		inputRef, paper_workflow.ArchiveReference{Ref: registryRef, SHA256: registrySHA})
	if err != nil {
		return nil, err
	}
	refresher, err := trading_api.NewPortfolioRefresher(accountID, registrySHA, maxAge, store,
		func(ctx context.Context) (trading_api.PortfolioRefreshInput, error) {
			watch, err := store.PortfolioWatchlist(ctx, accountID)
			if err != nil {
				return trading_api.PortfolioRefreshInput{}, err
			}
			prepared, err := preparer.Prepare(ctx, ledger, accountID, time.Now(), watch.Securities)
			if err != nil {
				return trading_api.PortfolioRefreshInput{}, err
			}
			securities := make([]jobs.ReportTarget, len(prepared.Bindings))
			for i, binding := range prepared.Bindings {
				securities[i] = jobs.ReportTarget{Symbol: binding.Symbol, SecurityID: binding.SecurityID}
			}
			return trading_api.PortfolioRefreshInput{
				Portfolio: prepared.Portfolio, MarketAsOf: prepared.MarketAsOf, PolicyVersion: prepared.PolicyVersion,
				WatchlistRevision:     watch.Revision,
				StrategyProfile:       prepared.StrategyProfile,
				AddOnlyCashReserveBPS: prepared.AddOnlyCashReserveBPS,
				RegistryRef:           prepared.IdentityRegistry.Ref, DataRef: prepared.DataManifest.Ref,
				DataSHA256: prepared.DataManifest.SHA256, Securities: securities,
			}, nil
		})
	if err != nil {
		return nil, err
	}
	if token != "" {
		handler, err := refresher.Handler(token)
		if err != nil {
			return nil, err
		}
		mux.Handle(trading_api.PortfolioRefreshPath, handler)
		mux.Handle(trading_api.PortfolioRefreshPath+"/", handler)
		watchlist, err := trading_api.NewPortfolioWatchlistHandler(accountID, token, store, paper, preparer.WatchlistCatalog,
			trading_api.PortfolioCollectionConfig{InputRef: inputRef, RegistryRef: registryRef, RegistrySHA256: registrySHA,
				Targets: preparer.CollectionTargets})
		if err != nil {
			return nil, err
		}
		mux.Handle(trading_api.PortfolioWatchlistPath, watchlist)
		mux.Handle(trading_api.PortfolioWatchlistPath+"/available", watchlist)
		mux.Handle(trading_api.PortfolioWatchlistPath+"/collection", watchlist)
	}
	if interval == 0 {
		return nil, nil
	}
	return func(ctx context.Context) {
		runPortfolioRefreshSchedule(ctx, interval, refresher.Start)
	}, nil
}

func portfolioRefreshToken() (string, error) {
	token, path := os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_REFRESH_TOKEN"), os.Getenv("TRADINGBOT_TELEGRAM_RESEARCH_REFRESH_TOKEN_FILE")
	if path == "" {
		return token, nil
	}
	if token != "" {
		return "", errors.New("configure only one Telegram research refresh token source")
	}
	handle, err := os.Open(path)
	if err != nil {
		return "", errors.New("open Telegram research refresh token file")
	}
	defer handle.Close()
	raw, err := io.ReadAll(io.LimitReader(handle, 128))
	if err != nil || len(raw) >= 128 || strings.TrimSpace(string(raw)) == "" {
		return "", errors.New("read Telegram research refresh token file")
	}
	return strings.TrimSpace(string(raw)), nil
}
