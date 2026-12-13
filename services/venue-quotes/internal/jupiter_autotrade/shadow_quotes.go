package jupiter_autotrade

import (
	"context"
	"errors"
	"time"

	"tradingbot/venue-quotes/internal/quotes"
)

type ShadowQuoter interface {
	Quote(context.Context, quotes.Request) (quotes.Observation, error)
}

func ShadowProbeAmount(value string) (string, error) {
	switch value {
	case "":
		return "10000000", nil // 10 USDC at six decimals.
	case "0":
		return "", nil
	default:
		if _, ok := quotes.PositiveAmount(value); !ok {
			return "", ErrStoreInvalid
		}
		return value, nil
	}
}

type shadowQuote struct {
	Status  string              `json:"status"`
	CheckAt time.Time           `json:"checked_at"`
	Quote   *quotes.Observation `json:"quote,omitempty"`
	Venues  []string            `json:"venues,omitempty"`
}

type shadowQuotePair struct {
	Asset   ShadowAsset `json:"asset"`
	Buy     shadowQuote `json:"buy"`
	Sell    shadowQuote `json:"sell"`
	LossBPS string      `json:"quoted_roundtrip_loss_bps,omitempty"`
}

func sampleShadowQuotes(ctx context.Context, market ShadowQuoter, assets []ShadowAsset, usdc string, notBefore time.Time) []shadowQuotePair {
	pairs := make([]shadowQuotePair, 0, len(assets))
	for _, asset := range assets {
		buy := readShadowQuote(ctx, market, quotes.Request{
			Network: quotes.SolanaMainnet, InputMint: USDCMint, OutputMint: asset.Mint, InAmount: usdc,
		}, notBefore)
		pair := shadowQuotePair{Asset: asset, Buy: buy, Sell: shadowQuote{Status: "no_buy_quote", CheckAt: time.Now().UTC()}}
		if buy.Quote != nil {
			pair.Sell = readShadowQuote(ctx, market, quotes.Request{
				Network: quotes.SolanaMainnet, InputMint: asset.Mint, OutputMint: USDCMint, InAmount: buy.Quote.OutAmount,
			}, buy.Quote.ObservedAt)
			if pair.Sell.Quote != nil && (buy.Quote.ProviderExpiresAt == nil ||
				buy.Quote.ProviderExpiresAt.After(pair.Sell.Quote.ObservedAt)) &&
				pair.Sell.Quote.ObservedAt.Sub(buy.Quote.ObservedAt) <= 5*time.Second {
				loss := shadowReturnBPS(usdc, pair.Sell.Quote.OutAmount)
				pair.LossBPS = loss.Neg(loss).FloatString(4)
			}
		}
		pairs = append(pairs, pair)
	}
	return pairs
}

func readShadowQuote(ctx context.Context, source ShadowQuoter, request quotes.Request, notBefore time.Time) shadowQuote {
	observation, err := source.Quote(ctx, request)
	checked := time.Now().UTC()
	result := shadowQuote{Status: "unavailable", CheckAt: checked}
	switch {
	case errors.Is(err, quotes.ErrRateLimited):
		result.Status = "rate_limited"
	case ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded):
		result.Status = "timed_out"
	case err == nil:
		out, validOut := quotes.PositiveAmount(observation.OutAmount)
		minimum, validMinimum := quotes.PositiveAmount(observation.MinOutAmount)
		if observation.Request != request || observation.Provider != "jupiter" || observation.Firmness != "indicative" ||
			len(observation.Route) > 64 || len(observation.ProviderRequestID) > 128 ||
			!validOut || !validMinimum || minimum > out || observation.RequestedAt.IsZero() ||
			observation.RequestedAt.Before(notBefore) || observation.ObservedAt.Before(observation.RequestedAt) ||
			observation.ObservedAt.After(checked) || observation.ProviderExpiresAt != nil &&
			!observation.ProviderExpiresAt.After(observation.ObservedAt) {
			result.Status = "invalid_observation"
			break
		}
		result.Status, result.Quote = "available", &observation
		for _, venue := range observation.RouteVenues {
			if len(venue) <= 64 && len(result.Venues) < 16 {
				result.Venues = append(result.Venues, venue)
			}
		}
	}
	return result
}
