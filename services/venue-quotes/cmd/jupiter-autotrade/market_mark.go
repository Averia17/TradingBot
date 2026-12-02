package main

import (
	"context"
	"errors"
	"math/big"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/quotes"
)

const rawNVDAxUnit = "100000000"

// rawNVDAxMark values 10^8 raw units regardless of the issuer's Scaled UI
// multiplier. Use the sell-side bid for research and purchase cost estimates,
// and the buy-side ask as the more conservative mark for sale cost estimates.
func rawNVDAxMark(ctx context.Context, market *jupiter.Client, usdc jupiter.Price, ask bool) (jupiter.Price, error) {
	bidRequest := quotes.Request{Network: quotes.SolanaMainnet, InputMint: jupiter_autotrade.NVDAxMint,
		OutputMint: jupiter_autotrade.USDCMint, InAmount: rawNVDAxUnit}
	bid, err := market.Quote(ctx, bidRequest)
	if err != nil || !currentMarkQuote(bid, bidRequest, time.Now().UTC()) {
		return jupiter.Price{}, errors.New("raw NVDAx bid unavailable")
	}
	mark := bid
	if ask {
		askRequest := quotes.Request{Network: quotes.SolanaMainnet, InputMint: jupiter_autotrade.USDCMint,
			OutputMint: jupiter_autotrade.NVDAxMint, InAmount: bid.OutAmount}
		mark, err = market.Quote(ctx, askRequest)
		now := time.Now().UTC()
		if err != nil || !currentMarkQuote(mark, askRequest, now) || !currentMarkQuote(bid, bidRequest, now) {
			return jupiter.Price{}, errors.New("raw NVDAx ask unavailable")
		}
	}
	price, ok := priceFromRawQuote(mark, usdc, ask)
	if !ok {
		return jupiter.Price{}, errors.New("raw NVDAx quote cannot be valued in USD")
	}
	return price, nil
}

func currentMarkQuote(quote quotes.Observation, request quotes.Request, now time.Time) bool {
	_, validAmount := quotes.PositiveAmount(quote.OutAmount)
	return quote.Request == request && validAmount && quote.Provider == "jupiter" && quote.Firmness == "indicative" &&
		!quote.ObservedAt.Before(quote.RequestedAt) && !quote.ObservedAt.After(now) && now.Sub(quote.ObservedAt) <= 15*time.Second &&
		(quote.ProviderExpiresAt == nil || now.Before(*quote.ProviderExpiresAt))
}

func priceFromRawQuote(quote quotes.Observation, usdc jupiter.Price, ask bool) (jupiter.Price, bool) {
	if usdc.Mint != jupiter_autotrade.USDCMint || usdc.Decimals != 6 {
		return jupiter.Price{}, false
	}
	rawUSDC, rawNVDAx := quote.OutAmount, quote.InAmount
	if ask {
		rawUSDC, rawNVDAx = quote.InAmount, quote.OutAmount
	}
	usd, ok := usdValue(rawUSDC, usdc)
	nvda, valid := quotes.PositiveAmount(rawNVDAx)
	if !ok || !valid || usd.Sign() <= 0 {
		return jupiter.Price{}, false
	}
	units := new(big.Rat).SetFrac(new(big.Int).SetUint64(nvda), big.NewInt(100_000_000))
	value := usd.Quo(usd, units)
	scale := big.NewInt(1_000_000_000_000)
	digits, remainder := new(big.Int), new(big.Int)
	digits.QuoRem(new(big.Int).Mul(value.Num(), scale), value.Denom(), remainder)
	if ask && remainder.Sign() != 0 {
		digits.Add(digits, big.NewInt(1))
	}
	price := new(big.Rat).SetFrac(digits, scale)
	return jupiter.Price{Mint: jupiter_autotrade.NVDAxMint, Decimals: 8, USDPrice: price.FloatString(12), ObservedAt: quote.ObservedAt}, price.Sign() > 0
}
