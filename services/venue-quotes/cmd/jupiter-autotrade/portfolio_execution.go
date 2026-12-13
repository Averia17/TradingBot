package main

import (
	"context"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
)

type portfolioExecution struct {
	*jupiter_autotrade.Execution
	executions map[string]*jupiter_autotrade.Execution
}

func (e portfolioExecution) Prepare(ctx context.Context, trade jupiter_autotrade.Trade) (jupiter_execution.Request, error) {
	if selected := e.executions[trade.AssetMint]; selected != nil {
		return selected.Prepare(ctx, trade)
	}
	return jupiter_execution.Request{}, jupiter_autotrade.ErrTradeRejected
}

func (e portfolioExecution) QuoteForReview(ctx context.Context, trade jupiter_autotrade.Trade) (jupiter.PreparedSwap, error) {
	if selected := e.executions[trade.AssetMint]; selected != nil {
		return selected.QuoteForReview(ctx, trade)
	}
	return jupiter.PreparedSwap{}, jupiter_autotrade.ErrTradeRejected
}

func (e portfolioExecution) PrepareApproved(ctx context.Context, review jupiter_autotrade.Review) (jupiter_execution.Request, error) {
	if selected := e.executions[review.Limit.Asset]; selected != nil {
		return selected.PrepareApproved(ctx, review)
	}
	return jupiter_execution.Request{}, jupiter_autotrade.ErrTradeRejected
}
