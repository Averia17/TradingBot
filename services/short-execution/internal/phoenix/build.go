package phoenix

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"strings"
	"time"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/phoenix_verify"
)

const (
	iocBuilder   = "/v1/ix/place-isolated-market-order-enhanced"
	marketPrefix = "phoenix-"
)

type BuildResult struct {
	Instructions        []phoenix_verify.Instruction
	Order               phoenix_verify.Order
	LiquidationPriceUSD string
}

type buildRequest struct {
	Authority      string `json:"authority"`
	Symbol         string `json:"symbol"`
	Side           string `json:"side"`
	NumBaseLots    uint64 `json:"numBaseLots"`
	MinBaseFill    uint64 `json:"minBaseLotsToFill"`
	MaxPriceTicks  uint64 `json:"maxPriceInTicks"`
	TransferAmount uint64 `json:"transferAmount"`
	PDAIndex       uint8  `json:"pdaIndex"`
	AllowCross     bool   `json:"allowCrossAndIsolatedForAsset"`
	FeePayer       string `json:"feePayer"`
	ReduceOnly     bool   `json:"isReduceOnly"`
	SkipParent     bool   `json:"skipTransferToParent"`
}

type marketConfig struct {
	Symbol          string `json:"symbol"`
	MarketPubkey    string `json:"marketPubkey"`
	Status          string `json:"marketStatus"`
	TickSize        uint64 `json:"tickSize"`
	BaseLotDecimals *uint8 `json:"baseLotsDecimals"`
	Metadata        struct {
		Class string `json:"assetClass"`
	} `json:"metadata"`
	Commodity struct {
		IsCommodity bool   `json:"isCommodity"`
		Status      string `json:"status"`
		AfterHours  *bool  `json:"isAfterHours"`
		Reopening   bool   `json:"isReopen"`
	} `json:"commodityMetadata"`
	LeverageTiers []struct {
		MaxLeverage exactDecimal `json:"maxLeverage"`
		MaxBaseLots uint64       `json:"maxSizeBaseLots"`
	} `json:"leverageTiers"`
}

func (c *Client) Build(ctx context.Context, intent execution.Intent) (BuildResult, error) {
	ctx, cancel := context.WithDeadline(ctx, minExpiry(intent.ExpiresAt))
	defer cancel()
	order, mark, quoteAt, err := c.preflight(ctx, intent)
	if err != nil {
		return BuildResult{}, err
	}
	side := "buy"
	opening := intent.Action == execution.OpenShort
	if opening {
		side = "sell"
	}
	request := buildRequest{
		Authority: c.authority, Symbol: intent.Symbol, Side: side, PDAIndex: c.pdaIndex,
		NumBaseLots: order.BaseLots, MinBaseFill: order.BaseLots, MaxPriceTicks: order.PriceTicks,
		FeePayer: c.authority, ReduceOnly: !opening, SkipParent: true,
	}
	var response struct {
		Instructions []phoenix_verify.Instruction `json:"instructions"`
		Liquidation  exactDecimal                 `json:"estimatedLiquidationPriceUsd"`
	}
	if _, err := c.request(ctx, http.MethodPost, iocBuilder, nil, request, &response); err != nil {
		return BuildResult{}, err
	}
	if !fresh(quoteAt, time.Now()) || ctx.Err() != nil {
		return BuildResult{}, errors.New("Phoenix IOC candidate expired before validation")
	}
	if len(response.Instructions) != 1 {
		return BuildResult{}, errors.New("Phoenix IOC candidate requires additional account or collateral instructions")
	}
	result := BuildResult{Instructions: response.Instructions, Order: order}
	if response.Liquidation.Value != nil {
		liquidation := response.Liquidation.Value
		if liquidation.Sign() <= 0 || (opening && liquidation.Cmp(mark) <= 0) {
			return BuildResult{}, errors.New("Phoenix liquidation estimate is incompatible with the short")
		}
		// Lower liquidation values are conservative for a short position.
		scale := big.NewInt(100_000_000)
		numerator := new(big.Int).Mul(liquidation.Num(), scale)
		value := new(big.Rat).SetFrac(numerator.Quo(numerator, liquidation.Denom()), scale)
		result.LiquidationPriceUSD = fixed(value, 8)
		representable := execution.Amount(result.LiquidationPriceUSD)
		if representable == nil || representable.Sign() <= 0 || (opening && representable.Cmp(mark) <= 0) {
			return BuildResult{}, errors.New("Phoenix liquidation estimate is outside the supported range")
		}
	} else if opening {
		return BuildResult{}, errors.New("Phoenix did not provide an isolated short liquidation estimate")
	}
	return result, nil
}

// Preflight refreshes the admission state for an already-built, signed order.
// It only reads state and calculates the exact expected IOC size and price.
func (c *Client) Preflight(ctx context.Context, intent execution.Intent) (phoenix_verify.Order, error) {
	ctx, cancel := context.WithDeadline(ctx, minExpiry(intent.ExpiresAt))
	defer cancel()
	order, _, _, err := c.preflight(ctx, intent)
	return order, err
}

func minExpiry(expires time.Time) time.Time {
	max := time.Now().Add(22 * time.Second)
	if expires.Before(max) {
		return expires
	}
	return max
}

func (c *Client) preflight(ctx context.Context, intent execution.Intent) (phoenix_verify.Order, *big.Rat, time.Time, error) {
	opening := intent.Action == execution.OpenShort
	if !validMarketIntent(intent) || intent.Mode != "live" || intent.Version != execution.Version ||
		!intent.ExpiresAt.After(time.Now()) {
		return phoenix_verify.Order{}, nil, time.Time{}, execution.ErrInvalid
	}
	quantity, price, collateral := execution.Amount(intent.Quantity), execution.Amount(intent.LimitPriceUSD),
		execution.Amount(intent.CollateralUSDC)
	if quantity == nil || price == nil || collateral == nil || quantity.Sign() <= 0 || price.Sign() <= 0 ||
		(opening && (intent.Leverage < 1 || intent.Leverage > 100 || collateral.Sign() <= 0)) ||
		(!opening && (intent.Leverage != 0 || collateral.Sign() != 0)) {
		return phoenix_verify.Order{}, nil, time.Time{}, execution.ErrInvalid
	}
	config, err := c.market(ctx, intent, opening)
	if err != nil {
		return phoenix_verify.Order{}, nil, time.Time{}, err
	}
	baseScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(*config.BaseLotDecimals)), nil)
	tickNumerator := new(big.Int).Mul(new(big.Int).SetUint64(config.TickSize), baseScale)
	tick := new(big.Rat).SetFrac(tickNumerator, big.NewInt(1_000_000))
	baseLots, exactSize := units(quantity, new(big.Rat).SetFrac(big.NewInt(1), baseScale))
	priceTicks, exactPrice := units(price, tick)
	if !exactSize || !exactPrice || baseLots > uint64(^uint64(0)>>1) {
		return phoenix_verify.Order{}, nil, time.Time{}, errors.New("Phoenix order is not representable in exact venue lots and ticks")
	}
	if opening && !config.allowsLeverage(baseLots, intent.Leverage) {
		return phoenix_verify.Order{}, nil, time.Time{}, errors.New("Phoenix market tier does not permit the requested leverage and size")
	}
	if err := c.admitTrader(ctx, intent, baseLots, collateral, opening); err != nil {
		return phoenix_verify.Order{}, nil, time.Time{}, err
	}
	mark, quoteAt, err := c.executableQuote(ctx, intent.Symbol, quantity, price, opening)
	if err != nil {
		return phoenix_verify.Order{}, nil, time.Time{}, err
	}
	adversePrice := price
	if mark.Cmp(price) > 0 {
		adversePrice = mark
	}
	if opening && new(big.Rat).Mul(quantity, adversePrice).Cmp(
		new(big.Rat).Mul(collateral, big.NewRat(int64(intent.Leverage), 1)),
	) > 0 {
		return phoenix_verify.Order{}, nil, time.Time{}, errors.New("Phoenix marked exposure exceeds the requested leverage")
	}
	if !fresh(quoteAt, time.Now()) || ctx.Err() != nil {
		return phoenix_verify.Order{}, nil, time.Time{}, errors.New("Phoenix IOC admission expired")
	}
	return phoenix_verify.Order{Action: intent.Action, BaseLots: baseLots, PriceTicks: priceTicks}, mark, quoteAt, nil
}

func validMarketIntent(intent execution.Intent) bool {
	if intent.Venue != "phoenix" || !symbolPattern.MatchString(intent.Symbol) ||
		(intent.Action != execution.OpenShort && intent.Action != execution.CloseShort) {
		return false
	}
	market, ok := strings.CutPrefix(intent.MarketID, marketPrefix)
	_, err := publicKey(market)
	return ok && err == nil
}

func (c *Client) market(ctx context.Context, intent execution.Intent, opening bool) (marketConfig, error) {
	var exchange struct {
		Active       bool   `json:"active"`
		RunningState string `json:"runningState"`
	}
	if _, err := c.request(ctx, http.MethodGet, "/v1/view/exchange/status", nil, nil, &exchange); err != nil {
		return marketConfig{}, err
	}
	if !exchange.Active || exchange.RunningState != "active" {
		return marketConfig{}, errors.New("Phoenix exchange is not active")
	}
	var config marketConfig
	if _, err := c.request(ctx, http.MethodGet, "/v1/view/exchange/market/"+intent.Symbol, nil, nil, &config); err != nil {
		return marketConfig{}, err
	}
	if config.Symbol != intent.Symbol || marketPrefix+config.MarketPubkey != intent.MarketID ||
		config.Status != "active" || config.Metadata.Class != "equities" || !config.Commodity.IsCommodity ||
		config.BaseLotDecimals == nil || *config.BaseLotDecimals > 8 || config.TickSize == 0 {
		return marketConfig{}, errors.New("Phoenix market identity, status or units are unsupported")
	}
	if opening && (config.Commodity.Status != "active" || config.Commodity.AfterHours == nil ||
		*config.Commodity.AfterHours || config.Commodity.Reopening) {
		return marketConfig{}, errors.New("Phoenix market is outside its external equity session")
	}
	return config, nil
}

func (config marketConfig) allowsLeverage(lots uint64, leverage int) bool {
	requested := big.NewRat(int64(leverage), 1)
	var previous uint64
	for _, tier := range config.LeverageTiers {
		if tier.MaxBaseLots <= previous || tier.MaxLeverage.Value == nil || tier.MaxLeverage.Value.Sign() <= 0 {
			return false
		}
		if lots <= tier.MaxBaseLots {
			return requested.Cmp(tier.MaxLeverage.Value) <= 0
		}
		previous = tier.MaxBaseLots
	}
	return false
}

func (c *Client) executableQuote(ctx context.Context, symbol string, quantity, limit *big.Rat, sell bool) (*big.Rat, time.Time, error) {
	var book struct {
		Symbol string           `json:"symbol"`
		Slot   uint64           `json:"slot"`
		Bids   [][]exactDecimal `json:"bids"`
		Asks   [][]exactDecimal `json:"asks"`
	}
	bookTime, err := c.request(ctx, http.MethodGet, "/v1/view/orderbook/"+symbol, nil, nil, &book)
	if err != nil {
		return nil, time.Time{}, err
	}
	if book.Symbol != symbol || book.Slot == 0 || !validLevels(book.Bids, true) || !validLevels(book.Asks, false) ||
		book.Bids[0][0].Value.Cmp(book.Asks[0][0].Value) > 0 {
		return nil, time.Time{}, errors.New("Phoenix order book lacks valid current depth")
	}
	levels := book.Asks
	if sell {
		levels = book.Bids
	}
	total := new(big.Rat)
	for _, row := range levels {
		price := row[0].Value.Cmp(limit)
		if (sell && price < 0) || (!sell && price > 0) {
			break
		}
		total.Add(total, row[1].Value)
	}
	if total.Cmp(quantity) < 0 {
		return nil, time.Time{}, errors.New("Phoenix depth at the approved price does not cover the IOC quantity")
	}
	var stats struct {
		Symbol    string       `json:"symbol"`
		Timestamp exactDecimal `json:"timestamp_ms"`
		Mark      exactDecimal `json:"mark_price"`
	}
	if _, err := c.request(ctx, http.MethodGet, "/v1/market/"+symbol+"/stats/latest", nil, nil, &stats); err != nil {
		return nil, time.Time{}, err
	}
	ts := stats.Timestamp.Value
	if stats.Symbol != symbol || stats.Mark.Value == nil || stats.Mark.Value.Sign() <= 0 ||
		ts == nil || !ts.IsInt() || !ts.Num().IsInt64() || ts.Sign() <= 0 {
		return nil, time.Time{}, errors.New("Phoenix market statistics are incomplete")
	}
	markTime := time.UnixMilli(ts.Num().Int64()).UTC()
	if !fresh(markTime, time.Now()) {
		return nil, time.Time{}, errors.New("Phoenix mark is stale")
	}
	observed := bookTime
	if markTime.Before(bookTime) {
		observed = markTime
	}
	// Selling at the approved limit still allows a better execution price.
	// Use the higher of current mark and best bid for a short exposure check.
	mark := stats.Mark.Value
	if sell && book.Bids[0][0].Value.Cmp(mark) > 0 {
		mark = book.Bids[0][0].Value
	}
	return mark, observed, nil
}

func validLevels(levels [][]exactDecimal, descending bool) bool {
	if len(levels) == 0 || len(levels) > 4096 {
		return false
	}
	var previous *big.Rat
	for _, row := range levels {
		if len(row) != 2 || row[0].Value == nil || row[0].Value.Sign() <= 0 ||
			row[1].Value == nil || row[1].Value.Sign() <= 0 {
			return false
		}
		if previous != nil {
			cmp := row[0].Value.Cmp(previous)
			if (descending && cmp >= 0) || (!descending && cmp <= 0) {
				return false
			}
		}
		previous = row[0].Value
	}
	return true
}
