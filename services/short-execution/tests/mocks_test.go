package tests

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/short-execution/internal/hyperliquid"
)

type hyperliquidFixture struct {
	broadcasts    atomic.Int32
	statusLookups atomic.Int32
	nonce         atomic.Uint64
	indexed       atomic.Bool
}

func newHyperliquidFixture(t *testing.T, remaining, filled string, lostReceipt bool) (*hyperliquidFixture, *hyperliquid.Client) {
	t.Helper()
	mock := &hyperliquidFixture{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("unexpected Hyperliquid request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var response any
		switch r.URL.Path {
		case "/exchange":
			var envelope hyperliquid.ExchangeRequest
			if err := json.NewDecoder(r.Body).Decode(&envelope); err != nil || len(envelope.Action.Orders) != 1 {
				t.Errorf("invalid signed order envelope: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			order := envelope.Action.Orders[0]
			if order.Asset != 110002 || order.IsBuy || order.ReduceOnly || order.Type.Limit.TIF != "Ioc" ||
				order.CLOID != "" || order.Price != "152.9" || order.Size != "1" || envelope.VaultAddress != nil || envelope.Signature.R == "" {
				t.Errorf("unexpected IOC body: %+v", order)
			}
			mock.broadcasts.Add(1)
			mock.nonce.Store(envelope.Nonce)
			if lostReceipt {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			response = map[string]any{"status": "ok", "response": map[string]any{"type": "order", "data": map[string]any{
				"statuses": []any{map[string]any{"filled": map[string]any{"oid": fixtureOrderID, "totalSz": filled, "avgPx": "153"}}},
			}}}
		case "/info":
			response = mock.info(t, r, remaining, filled)
		default:
			t.Errorf("Unexpected Hyperliquid path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := json.NewEncoder(w).Encode(response); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	client, err := hyperliquid.NewWithHTTP(server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	return mock, client
}

func (mock *hyperliquidFixture) info(t *testing.T, r *http.Request, remaining, filled string) any {
	var q struct {
		Type      string `json:"type"`
		User      string `json:"user"`
		Coin      string `json:"coin"`
		Dex       string `json:"dex"`
		OID       uint64 `json:"oid"`
		Start     int64  `json:"startTime"`
		End       int64  `json:"endTime"`
		Aggregate bool   `json:"aggregateByTime"`
	}
	if err := json.NewDecoder(r.Body).Decode(&q); err != nil {
		t.Errorf("invalid Hyperliquid info request: %v", err)
		return nil
	}
	now := time.Now().UnixMilli()
	agent := strings.ToLower(sdkFixtureAgent)
	usdc := map[string]string{"accountValue": "300", "totalNtlPos": "0", "totalRawUsd": "300", "totalMarginUsed": "0"}
	switch q.Type {
	case "userRole":
		if q.User != agent {
			t.Errorf("wrong API wallet: %s", q.User)
		}
		return map[string]any{"role": "agent", "data": map[string]string{"user": fixturePhantom}}
	case "extraAgents":
		if q.User != fixturePhantom {
			t.Errorf("wrong Phantom owner: %s", q.User)
		}
		return []any{map[string]any{"address": agent, "name": "fixture-agent", "validUntil": now + int64(time.Hour/time.Millisecond)}}
	case "perpDexs":
		return []any{nil, map[string]string{"name": "xyz"}}
	case "metaAndAssetCtxs":
		if q.Dex != "xyz" {
			t.Errorf("wrong HIP-3 deployment: %s", q.Dex)
		}
		return []any{map[string]any{"collateralToken": 0, "marginTables": []any{}, "universe": []any{
			map[string]string{"name": "xyz:XYZ100"}, map[string]string{"name": "xyz:TSLA"},
			map[string]any{"name": "xyz:NVDA", "szDecimals": 3, "maxLeverage": 10, "marginTableId": 10, "growthMode": "enabled"},
		}}, []any{nil, nil, map[string]string{"markPx": "153", "oraclePx": "152.8", "funding": "0.00000625"}}}
	case "clearinghouseState":
		if q.User != fixturePhantom || q.Dex != "xyz" {
			t.Errorf("wrong position account: %s/%s", q.User, q.Dex)
		}
		return map[string]any{"marginSummary": usdc, "crossMarginSummary": usdc, "crossMaintenanceMarginUsed": "0",
			"withdrawable": "300", "assetPositions": []any{}, "time": now}
	case "frontendOpenOrders":
		if q.User != fixturePhantom || q.Dex != "xyz" {
			t.Errorf("wrong order account: %s/%s", q.User, q.Dex)
		}
		return []any{}
	case "activeAssetData":
		if q.User != fixturePhantom || q.Coin != "xyz:NVDA" {
			t.Errorf("wrong active asset: %s/%s", q.User, q.Coin)
		}
		return map[string]any{"user": fixturePhantom, "coin": "xyz:NVDA", "markPx": "153",
			"leverage":    map[string]any{"type": "isolated", "value": 1, "rawUsd": "0"},
			"maxTradeSzs": [2]string{"2", "2"}, "availableToTrade": [2]string{"300", "300"}}
	case "l2Book":
		if q.Coin != "xyz:NVDA" {
			t.Errorf("wrong book: %s", q.Coin)
		}
		return map[string]any{"coin": "xyz:NVDA", "time": now, "levels": [][]hyperliquid.Level{
			{{Price: "153", Size: "1.5", Orders: 1}}, {{Price: "153.01", Size: "2", Orders: 1}},
		}}
	case "orderStatus":
		mock.statusLookups.Add(1)
		if q.OID != fixtureOrderID || q.User != fixturePhantom || mock.nonce.Load() == 0 {
			t.Errorf("order lookup did not use the exact acknowledged order ID and owner: %+v", q)
		}
		status := "filled"
		if remaining != "0" {
			status = "canceled"
		}
		order := hyperliquid.Order{OID: fixtureOrderID, Coin: "xyz:NVDA", Side: "A", LimitPrice: "152.9",
			OriginalSize: "1", Size: remaining, Timestamp: int64(mock.nonce.Load()), TIF: "Ioc"}
		return map[string]any{"status": "order", "order": hyperliquid.OrderStatus{Order: &order, Status: status, StatusTimestamp: now}}
	case "userFillsByTime":
		timestamp := int64(mock.nonce.Load())
		if q.User != fixturePhantom || q.Dex != "xyz" || q.Start > timestamp || q.End < timestamp || q.Aggregate {
			t.Errorf("unexpected fill query: %+v", q)
		}
		if !mock.indexed.Load() {
			return []any{}
		}
		return []hyperliquid.Fill{{Coin: "xyz:NVDA", Side: "A", Price: "153", Size: filled, StartPosition: "0.0", Direction: "Open Short",
			OID: fixtureOrderID, TID: fixtureTradeID, TimeMS: timestamp, Crossed: true, Fee: "0.05", FeeToken: "USDC", ClosedPnL: "0.0",
			Hash: "0x" + strings.Repeat("a", 64)}}
	case "userAbstraction":
		return "default"
	case "userFees":
		if q.User != fixturePhantom {
			t.Errorf("wrong fee account: %s", q.User)
		}
		return map[string]any{"feeSchedule": map[string]string{"cross": "0.00045"}, "userCrossRate": "0.000315"}
	default:
		t.Errorf("unhandled Hyperliquid info request: %s", q.Type)
		return nil
	}
}
