package hyperliquid

import (
	"context"
	"errors"
	"strings"
	"time"
)

type Order struct {
	Coin         string `json:"coin"`
	Side         string `json:"side"`
	LimitPrice   string `json:"limitPx"`
	Size         string `json:"sz"`
	OriginalSize string `json:"origSz"`
	CLOID        string `json:"cloid"`
	OID          uint64 `json:"oid"`
	Timestamp    int64  `json:"timestamp"`
	ReduceOnly   bool   `json:"reduceOnly"`
	IsTrigger    bool   `json:"isTrigger"`
	TIF          string `json:"tif"`
}

type OrderStatus struct {
	Status          string `json:"status"`
	Order           *Order `json:"order"`
	StatusTimestamp int64  `json:"statusTimestamp"`
}

func (c *Client) OpenOrders(ctx context.Context, user, dex string) ([]Order, error) {
	if !validAddress(user) || (dex != "" && !dexPattern.MatchString(dex)) {
		return nil, errors.New("invalid Hyperliquid order account scope")
	}
	var rows []Order
	if _, err := c.info(ctx, map[string]string{"type": "frontendOpenOrders", "user": strings.ToLower(user), "dex": dex}, &rows); err != nil {
		return nil, err
	}
	if rows == nil || len(rows) > 4096 {
		return nil, errors.New("invalid Hyperliquid open orders")
	}
	seen := make(map[uint64]bool, len(rows))
	for _, order := range rows {
		actualDex, _ := readDex(order.Coin)
		if !validOrder(order) || seen[order.OID] || (dex != "" && actualDex != dex) {
			return nil, errors.New("invalid Hyperliquid open order")
		}
		seen[order.OID] = true
	}
	return rows, nil
}

func (c *Client) OrderStatusByOID(ctx context.Context, user string, oid uint64) (OrderStatus, error) {
	if !validAddress(user) || oid == 0 {
		return OrderStatus{}, errors.New("invalid Hyperliquid order lookup")
	}
	var result struct {
		Status string       `json:"status"`
		Order  *OrderStatus `json:"order"`
	}
	if _, err := c.info(ctx, map[string]any{"type": "orderStatus", "user": strings.ToLower(user), "oid": oid}, &result); err != nil {
		return OrderStatus{}, err
	}
	if result.Status == "unknownOid" && result.Order == nil {
		return OrderStatus{Status: result.Status}, nil
	}
	if result.Status != "order" || result.Order == nil || result.Order.Order == nil || result.Order.Status == "" ||
		len(result.Order.Status) > 64 || result.Order.StatusTimestamp <= 0 || !validOrder(*result.Order.Order) ||
		result.Order.StatusTimestamp < result.Order.Order.Timestamp {
		return OrderStatus{}, errors.New("invalid Hyperliquid order status")
	}
	if result.Order.Order.OID != oid {
		return OrderStatus{}, errors.New("Hyperliquid order status returned another exchange order ID")
	}
	return *result.Order, nil
}

func validOrder(order Order) bool {
	size, original := Decimal(order.Size), Decimal(order.OriginalSize)
	return order.OID != 0 && order.Timestamp > 0 && len(order.Coin) >= 1 && len(order.Coin) <= 24 &&
		(order.Side == "A" || order.Side == "B") && nonnegative(order.LimitPrice) &&
		size != nil && size.Sign() >= 0 && original != nil && original.Sign() > 0 && size.Cmp(original) <= 0 &&
		(order.CLOID == "" || cloidPattern.MatchString(order.CLOID))
}

type Fill struct {
	Coin          string `json:"coin"`
	Price         string `json:"px"`
	Size          string `json:"sz"`
	Side          string `json:"side"`
	StartPosition string `json:"startPosition"`
	Direction     string `json:"dir"`
	ClosedPnL     string `json:"closedPnl"`
	Hash          string `json:"hash"`
	Fee           string `json:"fee"`
	FeeToken      string `json:"feeToken"`
	OID           uint64 `json:"oid"`
	TID           uint64 `json:"tid"`
	TimeMS        int64  `json:"time"`
	Crossed       bool   `json:"crossed"`
}

// Fills returns unaggregated fills for the requested HIP-3 DEX. A saturated
// response is rejected because the venue may have omitted any later fills.
func (c *Client) Fills(ctx context.Context, user, dex string, start, end time.Time) ([]Fill, error) {
	if !validAddress(user) || !dexPattern.MatchString(dex) || start.UnixMilli() <= 0 || end.Before(start) || end.Sub(start) > 7*24*time.Hour {
		return nil, errors.New("invalid Hyperliquid fill scope")
	}
	var rows []Fill
	if _, err := c.info(ctx, map[string]any{"type": "userFillsByTime", "user": strings.ToLower(user), "dex": dex,
		"startTime": start.UnixMilli(), "endTime": end.UnixMilli(), "aggregateByTime": false}, &rows); err != nil {
		return nil, err
	}
	if rows == nil || len(rows) >= 2000 {
		return nil, errors.New("incomplete Hyperliquid fills")
	}
	out := make([]Fill, 0, len(rows))
	seen := make(map[uint64]bool, len(rows))
	for _, row := range rows {
		actual, ok := readDex(row.Coin)
		// Some API versions return all DEXs even when a dex filter is supplied.
		if !ok || actual != dex {
			continue
		}
		if row.OID == 0 || row.TID == 0 || seen[row.TID] || !hashPattern.MatchString(row.Hash) ||
			row.TimeMS < start.UnixMilli() || row.TimeMS > end.UnixMilli() || (row.Side != "A" && row.Side != "B") ||
			!positive(row.Price) || !positive(row.Size) || Decimal(row.StartPosition) == nil || Decimal(row.ClosedPnL) == nil ||
			Decimal(row.Fee) == nil || row.FeeToken == "" || row.Direction == "" {
			return nil, errors.New("invalid Hyperliquid indexed fill")
		}
		seen[row.TID] = true
		out = append(out, row)
	}
	return out, nil
}
