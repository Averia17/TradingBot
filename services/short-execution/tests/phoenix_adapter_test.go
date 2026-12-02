package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/phoenix"
	"tradingbot/short-execution/internal/phoenix_verify"
)

func TestPhoenixAdapterBuildIOC(t *testing.T) {
	for _, testcase := range []struct {
		name       string
		action     string
		afterHours bool
		badDepth   bool
		errText    string
	}{
		{name: "open", action: execution.OpenShort},
		{name: "reduce_only_cover", action: execution.CloseShort, afterHours: true},
		{name: "external_session_closed", action: execution.OpenShort, afterHours: true, errText: "outside its external equity session"},
		{name: "too_little_depth", action: execution.OpenShort, badDepth: true, errText: "does not cover the IOC quantity"},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			packet, accounts, expected := phoenixIOCFixture(t, testcase.action)
			opening := testcase.action == execution.OpenShort
			intent := phoenixAdapterIntent(testcase.action, accounts.Orderbook)
			var builds atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				var response any
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/view/exchange/status":
					response = map[string]any{"active": true, "runningState": "active", "gated": true}
				case "GET /v1/view/exchange/market/NVDA":
					response = map[string]any{
						"symbol": intent.Symbol, "marketPubkey": accounts.Orderbook, "marketStatus": "active",
						"tickSize": 10, "baseLotsDecimals": 3, "metadata": map[string]any{"assetClass": "equities"},
						"commodityMetadata": map[string]any{"isCommodity": true, "status": "active", "isAfterHours": testcase.afterHours},
						"leverageTiers":     []map[string]any{{"maxLeverage": 5, "maxSizeBaseLots": 100000}},
					}
				case "GET /v1/trader/state/" + accounts.Authority:
					positions := []map[string]any{}
					if !opening {
						positions = append(positions, map[string]any{"symbol": intent.Symbol, "basePositionLots": "-7000"})
					}
					response = map[string]any{
						"authority": accounts.Authority, "traderPdaIndex": accounts.TraderPDAIndex, "slot": 10,
						"snapshot": map[string]any{"subaccounts": []map[string]any{
							{"subaccountIndex": 0, "collateral": "0"},
							{"subaccountIndex": accounts.SubaccountIndex, "collateral": "1200000000", "positions": positions},
						}},
					}
				case "GET /v1/view/trader/" + accounts.TraderAccount:
					state := "active"
					if !opening {
						state = "reduceOnly"
					}
					response = map[string]any{
						"authority": accounts.Authority, "traderKey": accounts.TraderAccount,
						"traderPdaIndex": accounts.TraderPDAIndex, "traderSubaccountIndex": accounts.SubaccountIndex,
						"state": state, "slot": 10, "collateralBalance": map[string]any{"value": 1200000000, "decimals": 6},
						"capabilities": map[string]any{
							"placeMarketOrder":    map[string]any{"immediate": true},
							"riskIncreasingTrade": map[string]any{"immediate": opening},
							"riskReducingTrade":   map[string]any{"immediate": !opening},
						},
					}
				case "GET /v1/trader/" + accounts.Authority + "/twap":
					response = map[string]any{"authority": accounts.Authority, "traderPdaIndex": accounts.TraderPDAIndex, "slot": 10, "accounts": []any{}}
				case "GET /v1/view/orderbook/NVDA":
					bid, ask, depth := "152.92", "152.93", "7.0"
					if !opening {
						bid, ask = "152.90", "152.92"
					}
					if testcase.badDepth {
						depth = "6.999"
					}
					response = map[string]any{"symbol": "NVDA", "slot": 10, "bids": [][]string{{bid, depth}}, "asks": [][]string{{ask, depth}}}
				case "GET /v1/market/NVDA/stats/latest":
					response = map[string]any{"timestamp_ms": time.Now().UnixMilli(), "mark_price": "152.92", "symbol": "NVDA"}
				case "POST /v1/ix/place-isolated-market-order-enhanced":
					builds.Add(1)
					side := "buy"
					if opening {
						side = "sell"
					}
					var req map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					want := map[string]string{
						"authority": strconv.Quote(accounts.Authority), "feePayer": strconv.Quote(accounts.Authority),
						"symbol": `"NVDA"`, "side": strconv.Quote(side), "pdaIndex": strconv.Itoa(int(accounts.TraderPDAIndex)),
						"numBaseLots": "7000", "minBaseLotsToFill": "7000", "maxPriceInTicks": "15292",
						"transferAmount": "0", "isReduceOnly": strconv.FormatBool(!opening),
						"skipTransferToParent": "true", "allowCrossAndIsolatedForAsset": "false",
					}
					if len(req) != len(want) {
						t.Errorf("unexpected builder fields: %v", req)
					}
					for k, v := range want {
						if string(req[k]) != v {
							t.Errorf("%s got %s want %s", k, req[k], v)
						}
					}
					response = map[string]any{"instructions": []phoenix_verify.Instruction{packet}}
					if opening {
						response.(map[string]any)["estimatedLiquidationPriceUsd"] = json.Number("300.010203049")
					}
				default:
					t.Errorf("unexpected venue request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if err := json.NewEncoder(w).Encode(response); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			venue, err := phoenix.NewWithHTTP(accounts.Authority, accounts.TraderPDAIndex, accounts.SubaccountIndex, accounts.TraderAccount, server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			order, err := venue.Preflight(t.Context(), intent)
			if testcase.errText != "" {
				if err == nil || !strings.Contains(err.Error(), testcase.errText) || builds.Load() != 0 {
					t.Fatalf("preflight did not reject order: order=%+v err=%v builds=%d", order, err, builds.Load())
				}
				return
			}
			if err != nil || order != expected || builds.Load() != 0 {
				t.Fatalf("invalid read-only preflight: %+v %v builds=%d", order, err, builds.Load())
			}
			built, err := venue.Build(t.Context(), intent)
			if err != nil || built.Order != expected || builds.Load() != 1 || (opening && built.LiquidationPriceUSD != "300.01020304") {
				t.Fatalf("invalid builder result: %+v %v builds=%d", built, err, builds.Load())
			}
			if _, err := phoenix_verify.Verify(built.Instructions, accounts, built.Order); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestPhoenixAdapterFills(t *testing.T) {
	for _, testcase := range []struct {
		name          string
		secondPrice   string
		includeSecond bool
		wantFills     int
		wantError     bool
	}{
		{name: "indexed_complete_across_pages", secondPrice: "152.94", includeSecond: true, wantFills: 2},
		{name: "indexed_partial", wantFills: 0},
		{name: "conflicting_fill_price", secondPrice: "152.91", includeSecond: true, wantError: true},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			_, accounts, _ := phoenixIOCFixture(t, execution.OpenShort)
			intent := phoenixAdapterIntent(execution.OpenShort, accounts.Orderbook)
			signature := solana.Signature{1, 2, 3}.String()
			makeFill := func(id int, before, after, delta, price string) map[string]any {
				return map[string]any{
					"signature": signature, "fillId": fmt.Sprintf("74c7ae33-a212-3023-8b2a-%012d", id),
					"slot": "1500", "traderPdaIndex": accounts.TraderPDAIndex, "subaccountIndex": accounts.SubaccountIndex,
					"marketSymbol": "NVDA", "instructionType": "PlaceMarketOrder", "tradeType": "market", "liquidity": "taker",
					"baseLotsBefore": before, "baseLotsAfter": after, "baseLotsDelta": delta, "price": price, "fees": "0.03",
				}
			}
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/v1/traders/"+accounts.TraderAccount+"/trades_v2" ||
					r.URL.Query().Get("market_symbol") != "NVDA" || r.URL.Query().Get("limit") != "100" {
					t.Errorf("unexpected trade history request %s %s", r.Method, r.URL)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				first := makeFill(1, "-4.25", "-7", "-2.75", "152.93")
				entries := []any{first, map[string]any{"signature": "different"}}
				var cursor any
				hasMore := testcase.includeSecond && r.URL.Query().Get("cursor") == ""
				if hasMore {
					cursor = "next-page"
				}
				if r.URL.Query().Get("cursor") == "next-page" {
					entries = []any{makeFill(2, "0", "-4.25", "-4.25", testcase.secondPrice)}
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"data": entries, "hasMore": hasMore, "nextCursor": cursor}); err != nil {
					t.Error(err)
				}
			}))
			t.Cleanup(server.Close)
			venue, err := phoenix.NewWithHTTP(accounts.Authority, accounts.TraderPDAIndex, accounts.SubaccountIndex, accounts.TraderAccount, server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			fills, err := venue.Fills(t.Context(), intent, signature)
			if (err != nil) != testcase.wantError || len(fills) != testcase.wantFills {
				t.Fatalf("unexpected fill evidence: %+v %v", fills, err)
			}
			if len(fills) == 2 && (fills[0].Quantity != "2.75" || fills[1].Quantity != "4.25" || fills[1].PriceUSD != "152.94" || fills[1].FeeUSDC != "0.03") {
				t.Fatalf("unexpected exact fill values: %+v", fills)
			}
		})
	}
}

func phoenixAdapterIntent(action, market string) execution.Intent {
	intent := execution.Intent{
		Version: execution.Version, Mode: "live", Venue: "phoenix", Action: action, Symbol: "NVDA",
		MarketID: "phoenix-" + market, Quantity: "7", LimitPriceUSD: "152.92", ExpiresAt: time.Now().Add(45 * time.Second),
		Leverage: 1, CollateralUSDC: "1200",
	}
	if action == execution.CloseShort {
		intent.Leverage, intent.CollateralUSDC = 0, "0"
	}
	return intent
}
