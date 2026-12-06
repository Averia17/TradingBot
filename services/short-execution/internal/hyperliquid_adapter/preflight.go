package hyperliquid_adapter

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"time"

	"tradingbot/short-execution/internal/execution"
)

func (a *Adapter) preflight(ctx context.Context, intent execution.Intent, expiresAt time.Time) (string, error) {
	if err := a.authorized(ctx, expiresAt); err != nil {
		return "", err
	}
	market, err := a.client.Market(ctx, intent.MarketID)
	ownerMarket := a.config.Markets[intent.Symbol]
	if err != nil || market.AssetID != ownerMarket.AssetID || market.Delisted || market.CollateralToken != 0 ||
		market.SizeDecimals < 0 || market.SizeDecimals > 6 ||
		decimalPlaces(intent.Quantity) > market.SizeDecimals || !validPrice(intent.LimitPriceUSD, market.SizeDecimals) {
		return "", errors.New("Hyperliquid market identity, collateral or precision is incompatible with the order")
	}
	positions, err := a.client.Account(ctx, a.config.PhantomAddress, dex)
	if err != nil || !freshMS(positions.TimeMS, 20*time.Second) {
		return "", errors.New("Hyperliquid account state is unavailable")
	}
	orders, err := a.client.OpenOrders(ctx, a.config.PhantomAddress, dex)
	if err != nil || len(orders) != 0 {
		return "", errors.New("Hyperliquid account has pending orders or unknown open-order state")
	}
	if intent.Action == execution.CloseShort {
		for _, asset := range positions.AssetPositions {
			p := asset.Position
			size, valid := strings.CutPrefix(p.Size, "-")
			if p.Coin == intent.MarketID && valid && positive(size) != nil &&
				positive(size).Cmp(positive(intent.Quantity)) >= 0 {
				_, err := a.executableBook(ctx, intent)
				return "", err
			}
		}
		return "", errors.New("Hyperliquid close exceeds the actual short position")
	}
	if len(positions.AssetPositions) != 0 || intent.Leverage > market.MaxLeverage ||
		market.MarginTableID < 1 || market.MarginTableID >= 50 || market.MarginTableID != market.MaxLeverage {
		return "", errors.New("Hyperliquid open requires an empty Trade[XYZ] account and supported flat margin tier")
	}
	active, err := a.client.ActiveAsset(ctx, a.config.PhantomAddress, intent.MarketID)
	if err != nil || active.Coin != intent.MarketID || !strings.EqualFold(active.User, a.config.PhantomAddress) ||
		active.Leverage.Type != "isolated" || active.Leverage.Value != intent.Leverage {
		return "", errors.New("configure the selected isolated leverage on the Phantom account before preparing a short")
	}
	quantity, funds := positive(intent.Quantity), positive(intent.CollateralUSDC)
	mark, available, maxSell := positive(active.MarkPrice), positive(active.AvailableToTrade[1]), positive(active.MaxTradeSizes[1])
	if mark == nil || available == nil || maxSell == nil || maxSell.Cmp(quantity) < 0 || funds == nil {
		return "", errors.New("Hyperliquid sell-side collateral or capacity is unavailable")
	}
	mode, err := a.client.UserAbstraction(ctx, a.config.PhantomAddress)
	if err != nil {
		return "", err
	}
	switch mode {
	case "default", "disabled":
		withdrawable := positive(positions.Withdrawable)
		if withdrawable == nil {
			return "", errors.New("no available USDC in the Trade[XYZ] margin account")
		}
		available = minRat(available, withdrawable)
	case "unifiedAccount":
		spot, err := a.client.SpotBalances(ctx, a.config.PhantomAddress)
		if err != nil {
			return "", err
		}
		var usdc *big.Rat
		for _, balance := range spot {
			if balance.Token != nil && *balance.Token == 0 && balance.Coin == "USDC" {
				total, hold := execution.Amount(balance.Total), execution.Amount(balance.Hold)
				if total != nil && hold != nil {
					usdc = new(big.Rat).Sub(total, hold)
				}
				break
			}
		}
		if usdc == nil || usdc.Sign() <= 0 {
			return "", errors.New("no available USDC in the unified account")
		}
		available = minRat(available, usdc)
	default:
		return "", errors.New("short opens require a Standard or Unified Hyperliquid margin account")
	}
	bestBid, err := a.executableBook(ctx, intent)
	if err != nil {
		return "", err
	}
	notional := new(big.Rat).Mul(quantity, maxRat(bestBid, mark))
	margin := new(big.Rat).Quo(notional, big.NewRat(int64(intent.Leverage), 1))
	feeRate := big.NewRat(int64(a.config.MaxTakerFeeBPS), 10_000)
	baseFee, err := a.client.BaseTakerFee(ctx, a.config.PhantomAddress)
	baseRate := positive(baseFee)
	if err != nil || baseRate == nil {
		return "", errors.New("Hyperliquid fee schedule is unavailable")
	}
	// Hyperliquid's HIP-3 rules cap the deployer at the discounted base
	// rate in growth mode and at triple the full base rate otherwise.
	// Above a 100% deployer share the protocol charge matches the deployer's.
	feeMultiplier := big.NewRat(6, 1)
	if market.GrowthMode == "enabled" {
		feeMultiplier = big.NewRat(1, 5)
	}
	if new(big.Rat).Mul(baseRate, feeMultiplier).Cmp(feeRate) > 0 {
		return "", execution.ErrFeeLimit
	}
	required := new(big.Rat).Add(margin, new(big.Rat).Mul(notional, feeRate))
	if notional.Cmp(big.NewRat(10, 1)) < 0 {
		return "", execution.ErrMinimumNotional
	}
	if required.Cmp(available) > 0 || required.Cmp(funds) > 0 {
		return "", execution.ErrCollateralLimit
	}
	// Lowest admitted sell price provides the conservative mark liquidation
	// estimate with flat maintenance and a reserve for the policy fee bound.
	lev := int64(intent.Leverage)
	maintenance := big.NewRat(1, int64(2*market.MaxLeverage))
	initialPerUnit := new(big.Rat).Sub(big.NewRat(lev+1, lev), feeRate)
	estimate := new(big.Rat).Mul(positive(intent.LimitPriceUSD), initialPerUnit)
	estimate.Quo(estimate, new(big.Rat).Add(big.NewRat(1, 1), maintenance))
	stressedMark := new(big.Rat).Mul(mark, big.NewRat(int64(10_000+a.config.MinLiquidationBufferBPS), 10_000))
	if estimate.Cmp(stressedMark) <= 0 {
		return "", errors.New("Hyperliquid projected liquidation is inside the owner's mark-price buffer")
	}
	return decimalFloor(estimate, 8), nil
}

func (a *Adapter) executableBook(ctx context.Context, intent execution.Intent) (*big.Rat, error) {
	book, err := a.client.Book(ctx, intent.MarketID)
	if err != nil || book.Coin != intent.MarketID || !freshMS(book.TimeMS, 15*time.Second) {
		return nil, errors.New("Hyperliquid book is stale or unavailable")
	}
	levels := book.Bids
	isBuy := intent.Action == execution.CloseShort
	if isBuy {
		levels = book.Asks
	}
	limit := positive(intent.LimitPriceUSD)
	remaining := positive(intent.Quantity)
	var best *big.Rat
	for _, level := range levels {
		price, size := positive(level.Price), positive(level.Size)
		if price == nil || size == nil {
			return nil, errors.New("Hyperliquid returned malformed book depth")
		}
		if (isBuy && price.Cmp(limit) > 0) || (!isBuy && price.Cmp(limit) < 0) {
			break
		}
		if best == nil {
			best = price
		}
		remaining.Sub(remaining, size)
		if remaining.Sign() <= 0 {
			return best, nil
		}
	}
	return nil, errors.New("Hyperliquid has insufficient depth at the approved limit")
}

func validPrice(amount string, sizeDecimals int) bool {
	amount = canonicalAmount(amount)
	digits := decimalPlaces(amount)
	return digits == 0 || (digits <= 6-sizeDecimals &&
		len(strings.TrimLeft(strings.ReplaceAll(amount, ".", ""), "0")) <= 5)
}

func decimalPlaces(amount string) int {
	_, decimals, _ := strings.Cut(canonicalAmount(amount), ".")
	return len(decimals)
}

func freshMS(ms int64, maximumAge time.Duration) bool {
	now := time.Now()
	observed := time.UnixMilli(ms)
	return !observed.After(now.Add(time.Second)) && now.Sub(observed) <= maximumAge
}

func maxRat(a, b *big.Rat) *big.Rat {
	if a.Cmp(b) >= 0 {
		return a
	}
	return b
}

func minRat(a, b *big.Rat) *big.Rat {
	if a.Cmp(b) <= 0 {
		return a
	}
	return b
}

func decimalFloor(value *big.Rat, decimals int) string {
	scale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil)
	units := new(big.Int).Quo(new(big.Int).Mul(value.Num(), scale), value.Denom())
	return canonicalAmount(new(big.Rat).SetFrac(units, scale).FloatString(decimals))
}
