package jupiter_autotrade

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"sync"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
	"tradingbot/venue-quotes/internal/yahoo_finance"
)

const (
	shadowStockSkew = time.Minute
	shadowChainSkew = 30 * time.Second
	shadowSideSkew  = 5 * time.Second
)

// ShadowReferenceSource supplies public market data for diagnostics after selection.
type ShadowReferenceSource struct {
	Stock func(context.Context, string) (yahoo_finance.StockTrade, error)
	Mint  func(context.Context, string) (solana_balance.XStockMintObservation, error)
	FX    func(context.Context, string) (jupiter.Price, error)
}

type shadowReferenceMark struct {
	Status   string                    `json:"status"`
	Stock    *yahoo_finance.StockTrade `json:"stock,omitempty"`
	USDCUSD  *jupiter.Price            `json:"usdc_usd,omitempty"`
	Scale    *shadowMintScale          `json:"scale,omitempty"`
	Opposite *quotes.Observation       `json:"opposite_quote,omitempty"`
	Premium  string                    `json:"side_premium_bps,omitempty"`
}

type shadowMintScale struct {
	Multiplier string    `json:"multiplier"`
	ChainAt    time.Time `json:"chain_at"`
	Slot       uint64    `json:"slot,string"`
	MintSHA256 string    `json:"mint_sha256"`
}

type shadowMarkTarget struct {
	quote    *quotes.Observation
	opposite *quotes.Observation
	mark     **shadowReferenceMark
}

func sampleShadowReferences(ctx context.Context, source *ShadowReferenceSource, targets []shadowMarkTarget) {
	if source == nil {
		return
	}
	fx := sync.OnceValues(func() (jupiter.Price, error) { return source.FX(ctx, USDCMint) })
	seen := make(map[*quotes.Observation]*shadowReferenceMark, len(targets))
	var workers sync.WaitGroup
	for _, target := range targets {
		if target.quote == nil {
			continue
		}
		mark := seen[target.quote]
		if mark == nil {
			mark = new(shadowReferenceMark)
			seen[target.quote] = mark
			workers.Go(func() {
				*mark = captureShadowReference(ctx, source, fx, target.quote, target.opposite)
			})
		}
		*target.mark = mark
	}
	workers.Wait()
}

func captureShadowReference(ctx context.Context, source *ShadowReferenceSource, fx func() (jupiter.Price, error),
	quote, opposite *quotes.Observation) shadowReferenceMark {
	mark := shadowReferenceMark{Status: "outside_regular_session"}
	if !shadowRegularSession(quote.ObservedAt) {
		return mark
	}
	mint := quote.InputMint
	if mint == USDCMint {
		mint = quote.OutputMint
	}
	symbol := solana_balance.XStockSymbol(mint)
	mark.Status = "asset_unavailable"
	if symbol == "" {
		return mark
	}
	var chain solana_balance.XStockMintObservation
	var currency jupiter.Price
	var chainErr, fxErr error
	var workers sync.WaitGroup
	workers.Go(func() { chain, chainErr = source.Mint(ctx, mint) })
	workers.Go(func() { currency, fxErr = fx() })
	stock, stockErr := source.Stock(ctx, strings.TrimSuffix(symbol, "x"))
	workers.Wait()

	if errors.Is(stockErr, yahoo_finance.ErrRateLimited) {
		mark.Status = "stock_rate_limited"
		return mark
	}
	if stockErr != nil {
		mark.Status = "stock_unavailable"
		return mark
	}
	equity, ok := parseResearchPrice(stock.PriceUSD)
	if !ok || stock.Provider != "yahoo-finance" || stock.Symbol != strings.TrimSuffix(symbol, "x") || stock.TradeAt.After(stock.ObservedAt) {
		mark.Status = "stock_unavailable"
		return mark
	}
	mark.Stock = &stock
	if !shadowRegularSession(stock.TradeAt) || !shadowNear(stock.TradeAt, quote.ObservedAt, shadowStockSkew) ||
		!shadowNear(stock.ObservedAt, quote.ObservedAt, shadowChainSkew) {
		mark.Status = "stock_stale"
		return mark
	}
	chainAt := time.Unix(chain.ChainUnixTimestamp, 0).UTC()
	activation := time.Unix(chain.Scale.NewEffectiveUnix, 0)
	if chainErr != nil || chain.Mint != mint || chain.Symbol != symbol || chain.ContextSlot == 0 ||
		chain.ChainUnixTimestamp <= 0 || !researchHashPattern.MatchString(chain.MintDataSHA256) ||
		!shadowNear(chainAt, quote.ObservedAt, shadowChainSkew) ||
		!shadowNear(chain.ObservedAt, quote.ObservedAt, shadowChainSkew) ||
		chainAt.After(chain.ObservedAt) ||
		chain.Scale.Multiplier != chain.Scale.NewMultiplier && chainAt.Before(activation) != quote.ObservedAt.Before(activation) {
		mark.Status = "scale_unavailable"
		return mark
	}
	cashRaw, tokenRaw := shadowAmounts(quote)
	normalized, err := chain.NormalizeAmount(tokenRaw)
	quantity, validQuantity := new(big.Rat).SetString(normalized)
	if err != nil || !validQuantity || quantity.Sign() <= 0 {
		mark.Status = "scale_unavailable"
		return mark
	}
	mark.Scale = &shadowMintScale{chain.Scale.EffectiveMultiplier, chainAt, chain.ContextSlot, chain.MintDataSHA256}
	rate, validRate := parseResearchPrice(currency.USDPrice)
	if fxErr != nil || !validRate || currency.Mint != USDCMint || currency.Network != quotes.SolanaMainnet ||
		currency.Decimals != 6 || currency.BlockID == 0 || currency.RequestedAt.IsZero() ||
		currency.ObservedAt.Before(currency.RequestedAt) || !shadowNear(currency.ObservedAt, quote.ObservedAt, shadowChainSkew) {
		mark.Status = "usdc_usd_unavailable"
		return mark
	}
	raw, validCash := quotes.PositiveAmount(cashRaw)
	if !validCash {
		mark.Status = "quote_invalid"
		return mark
	}
	cash := researchRawUnits(raw, 6)
	cash.Mul(cash, rate)
	fair := quantity.Mul(quantity, equity)
	premium := cash.Quo(cash, fair).Sub(cash, big.NewRat(1, 1))
	mark.Status, mark.USDCUSD, mark.Premium = "available", &currency, premium.Mul(premium, big.NewRat(10_000, 1)).FloatString(4)
	if opposite != nil && !opposite.ObservedAt.Before(quote.ObservedAt) &&
		(opposite.InputMint == quote.OutputMint && opposite.OutputMint == quote.InputMint) &&
		(quote.ProviderExpiresAt == nil || quote.ProviderExpiresAt.After(opposite.ObservedAt)) &&
		shadowNear(quote.ObservedAt, opposite.ObservedAt, shadowSideSkew) {
		mark.Opposite = opposite
	}
	return mark
}

func shadowAmounts(quote *quotes.Observation) (cashRaw, tokenRaw string) {
	if quote.InputMint == USDCMint {
		return quote.InAmount, quote.OutAmount
	}
	return quote.OutAmount, quote.InAmount
}

func shadowNear(a, b time.Time, limit time.Duration) bool {
	return !a.IsZero() && !b.IsZero() && a.Sub(b).Abs() <= limit
}
