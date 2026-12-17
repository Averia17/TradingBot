package main

import (
	"context"
	"errors"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
)

type manualBuyAttempt struct {
	buy    jupiter_autotrade.ManualBuy
	status string
}

func pollManualBuy(ctx context.Context, control *jupiter_autotrade.Control, getenv func(string) string,
	accountDSN, executionDSN string, report alertReporter) error {
	query, cancel := context.WithTimeout(ctx, 2*time.Second)
	buy, err := control.NextManualBuy(query)
	cancel()
	if err != nil || buy == nil {
		return err
	}
	attempt := manualBuyAttempt{buy: *buy, status: jupiter_autotrade.ManualBuyQuoteUnavailable}
	if jupiter_autotrade.XStocksResearchOpen(time.Now()) {
		quote, cancel := context.WithTimeout(ctx, 40*time.Second)
		err = scheduled(quote, getenv, accountDSN, executionDSN, false, nil, &attempt, report)
		cancel()
	} else {
		attempt.status = jupiter_autotrade.ManualBuyBlocked
	}
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	return errors.Join(err, control.FinishManualBuy(finish, *buy, attempt.status))
}

func (a *manualBuyAttempt) stage(ctx context.Context, config settings, wallet jupiter_autotrade.Wallet,
	control *jupiter_autotrade.Control, executor portfolioExecution) error {
	research, err := portfolioResearchConfig(config, wallet)
	if err != nil {
		return err
	}
	var mint string
	for index, binding := range research.Scope.Securities {
		if binding.Symbol == a.buy.Symbol {
			mint = research.TradableMints[index]
			break
		}
	}
	if mint == "" {
		a.status = jupiter_autotrade.ManualBuyRouteUnavailable
		return nil
	}
	a.status, err = control.StageManualBuy(ctx, a.buy, mint, wallet, executor.QuoteForReview)
	return err
}
