package main

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"sync"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const wrappedSOLMint = "So11111111111111111111111111111111111111112"

func priceCostCheck(market *jupiter.Client, chain *solana_balance.Client) func(context.Context, jupiter_autotrade.Trade, jupiter.PreparedSwap) error {
	return func(ctx context.Context, trade jupiter_autotrade.Trade, candidate jupiter.PreparedSwap) error {
		snapshot, err := chain.Balances(ctx, true)
		if err != nil {
			return errors.New("could not anchor execution cost prices to a finalized slot")
		}
		var usdc, native jupiter.Price
		var usdErr, nativeErr error
		var requests sync.WaitGroup
		requests.Go(func() { usdc, usdErr = market.Price(ctx, jupiter_autotrade.USDCMint) })
		requests.Go(func() { native, nativeErr = market.Price(ctx, wrappedSOLMint) })
		requests.Wait()
		if usdErr != nil || nativeErr != nil {
			return errors.New("fresh USD marks for execution cost are unavailable")
		}
		nvda, err := rawNVDAxMark(ctx, market, usdc, trade.Side == "SELL")
		now := time.Now().UTC()
		if err != nil || !currentPrice(usdc, jupiter_autotrade.USDCMint, 6, snapshot.Native.Slot, now) ||
			!currentPrice(native, wrappedSOLMint, 9, snapshot.Native.Slot, now) {
			return errors.New("fresh USD marks for execution cost are unavailable")
		}
		input, output := usdc, nvda
		if trade.Side == "SELL" {
			input, output = output, input
		}
		if !withinCostLimit(candidate, input, output, native, trade.MaxExecutionCostBPS) {
			return errors.New("conservative execution cost exceeds the research limit")
		}
		return nil
	}
}

func withinCostLimit(candidate jupiter.PreparedSwap, input, output, native jupiter.Price, maxBPS uint16) bool {
	if candidate.InputMint != input.Mint || candidate.OutputMint != output.Mint || native.Mint != wrappedSOLMint || maxBPS > 1000 {
		return false
	}
	in, validInput := usdValue(candidate.InAmount, input)
	out, validOutput := usdValue(candidate.MinOutAmount, output)
	if !validInput || !validOutput || in.Sign() <= 0 || out.Sign() <= 0 {
		return false
	}
	// The minimum output already accounts for the quoted swap fee and allowed
	// slippage. Count the independently verified SOL fees on top of any loss.
	cost := new(big.Rat).Sub(in, out)
	if cost.Sign() < 0 {
		cost.SetInt64(0)
	}
	for _, fee := range []string{candidate.SignatureFeeLamports, candidate.PriorityFeeLamports, candidate.RentFeeLamports} {
		value, valid := usdValue(fee, native)
		if !valid {
			return false
		}
		cost.Add(cost, value)
	}
	limit := new(big.Rat).Mul(in, big.NewRat(int64(maxBPS), 10_000))
	return cost.Cmp(limit) <= 0
}

func usdValue(raw string, price jupiter.Price) (*big.Rat, bool) {
	amount, err := strconv.ParseUint(raw, 10, 64)
	mark, valid := new(big.Rat).SetString(price.USDPrice)
	if err != nil || !valid || mark.Sign() <= 0 || strconv.FormatUint(amount, 10) != raw || price.Decimals > 9 {
		return nil, false
	}
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(price.Decimals)), nil)
	units := new(big.Rat).SetFrac(new(big.Int).SetUint64(amount), scale)
	return units.Mul(units, mark), true
}
