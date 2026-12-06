package hyperliquid_adapter

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"time"

	"tradingbot/short-execution/internal/execution"
)

func (a *Adapter) Reconcile(ctx context.Context, prepared execution.Prepared, signature, orderID string) (execution.Reconciliation, error) {
	out := execution.Reconciliation{Signature: signature}
	// Hyperliquid HIP-3 orders omit the client ID. A lost acknowledgement
	// cannot safely be recovered by guessing from the account's trade history.
	if orderID == "" {
		return out, nil
	}
	oid, err := strconv.ParseUint(orderID, 10, 64)
	if err != nil || oid == 0 {
		return out, errors.New("invalid Hyperliquid order ID")
	}
	message, _, err := a.checkedOrder(prepared)
	if err != nil {
		return out, err
	}
	status, err := a.client.OrderStatusByOID(ctx, a.config.PhantomAddress, oid)
	if err != nil || status.Order == nil {
		return out, err
	}
	intent, order := prepared.Intent, status.Order
	isClose := intent.Action == execution.CloseShort
	side, direction := "A", "Open Short"
	if isClose {
		side, direction = "B", "Close Short"
	}
	quantity, limit := positive(intent.Quantity), positive(intent.LimitPriceUSD)
	original, price := positive(order.OriginalSize), positive(order.LimitPrice)
	if order.OID != oid || order.Coin != intent.MarketID || order.Side != side || order.ReduceOnly != isClose ||
		order.IsTrigger || order.CLOID != "" || original == nil || original.Cmp(quantity) != 0 ||
		price == nil || price.Cmp(limit) != 0 || order.Timestamp < int64(message.Nonce)-1000 ||
		order.Timestamp > int64(message.ExpiresAfter)+1000 {
		return out, errors.New("Hyperliquid order status differs from the signed action")
	}
	expected := new(big.Rat).Set(quantity)
	switch status.Status {
	case "filled":
	case "canceled", "marginCanceled", "openInterestCapCanceled", "selfTradeCanceled", "reduceOnlyCanceled",
		"delistedCanceled", "liquidatedCanceled", "scheduledCancel", "iocCancelRejected":
		remaining := execution.Amount(order.Size)
		if remaining == nil || remaining.Cmp(quantity) > 0 {
			return out, errors.New("invalid remaining size for canceled Hyperliquid order")
		}
		expected.Sub(expected, remaining)
	default:
		return out, nil
	}
	start := time.UnixMilli(int64(message.Nonce) - 1000)
	end := time.UnixMilli(int64(message.ExpiresAfter) + 1000)
	fills, err := a.client.Fills(ctx, a.config.PhantomAddress, dex, start, end)
	if err != nil {
		return out, err
	}
	var matched []execution.Fill
	seen := map[uint64]bool{}
	total := new(big.Rat)
	for _, fill := range fills {
		if fill.OID != oid {
			continue
		}
		size, price, fee := positive(fill.Size), positive(fill.Price), execution.Amount(strings.TrimPrefix(fill.Fee, "-"))
		if fill.Coin != intent.MarketID || fill.Side != side || fill.Direction != direction ||
			!fill.Crossed || fill.TID == 0 || seen[fill.TID] || fill.FeeToken != "USDC" ||
			size == nil || price == nil || fee == nil ||
			(isClose && price.Cmp(limit) > 0) || (!isClose && price.Cmp(limit) < 0) {
			return out, errors.New("Hyperliquid fill differs from the signed action")
		}
		seen[fill.TID] = true
		total.Add(total, size)
		matched = append(matched, execution.Fill{
			ID: strconv.FormatUint(fill.TID, 10), Quantity: fill.Size, PriceUSD: fill.Price, FeeUSDC: fill.Fee,
		})
	}
	switch total.Cmp(expected) {
	case -1:
		return out, nil
	case 1:
		return out, errors.New("Hyperliquid fills exceed executed order size")
	}
	out.Finalized, out.Failed, out.Fills = true, total.Sign() == 0, matched
	return out, nil
}
