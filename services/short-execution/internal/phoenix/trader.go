package phoenix

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"strconv"

	"tradingbot/short-execution/internal/execution"
)

type traderPosition struct {
	Symbol              string            `json:"symbol"`
	BaseLots            string            `json:"basePositionLots"`
	TakeProfit          []json.RawMessage `json:"takeProfitTriggers"`
	StopLoss            []json.RawMessage `json:"stopLossTriggers"`
	ConditionalProfit   []json.RawMessage `json:"conditionalTakeProfitTriggers"`
	ConditionalStopLoss []json.RawMessage `json:"conditionalStopLossTriggers"`
}

type traderSubaccount struct {
	Index         *uint8            `json:"subaccountIndex"`
	Collateral    string            `json:"collateral"`
	Positions     []traderPosition  `json:"positions"`
	Orders        []json.RawMessage `json:"orders"`
	Splines       []json.RawMessage `json:"splines"`
	Triggers      []json.RawMessage `json:"triggers"`
	Escrows       []json.RawMessage `json:"escrowRequests"`
	MarginError   string            `json:"marginError"`
	LockedDeposit *struct {
		LockedQuoteLots string `json:"lockedQuoteLots"`
	} `json:"lockedDeposit"`
	SpotCollaterals []struct {
		Balance string `json:"balance"`
	} `json:"spotCollaterals"`
}

type traderSnapshot struct {
	Authority string `json:"authority"`
	PDAIndex  *uint8 `json:"traderPdaIndex"`
	Slot      uint64 `json:"slot"`
	Snapshot  struct {
		Subaccounts []traderSubaccount `json:"subaccounts"`
	} `json:"snapshot"`
}

type capability struct {
	Immediate bool `json:"immediate"`
}

type traderView struct {
	Authority       string `json:"authority"`
	Trader          string `json:"traderKey"`
	PDAIndex        *uint8 `json:"traderPdaIndex"`
	SubaccountIndex *uint8 `json:"traderSubaccountIndex"`
	State           string `json:"state"`
	Slot            uint64 `json:"slot"`
	Capabilities    struct {
		MarketOrder    capability `json:"placeMarketOrder"`
		RiskIncreasing capability `json:"riskIncreasingTrade"`
		RiskReducing   capability `json:"riskReducingTrade"`
	} `json:"capabilities"`
	Collateral struct {
		Value    exactDecimal `json:"value"`
		Decimals *int         `json:"decimals"`
	} `json:"collateralBalance"`
}

func (c *Client) admitTrader(ctx context.Context, intent execution.Intent, baseLots uint64, collateral *big.Rat, opening bool) error {
	var snapshot traderSnapshot
	index := strconv.FormatUint(uint64(c.pdaIndex), 10)
	if _, err := c.request(ctx, http.MethodGet, "/v1/trader/state/"+c.authority,
		url.Values{"traderPdaIndex": {index}}, nil, &snapshot); err != nil {
		return err
	}
	if snapshot.Authority != c.authority || snapshot.PDAIndex == nil || *snapshot.PDAIndex != c.pdaIndex ||
		snapshot.Slot == 0 || len(snapshot.Snapshot.Subaccounts) < 2 || len(snapshot.Snapshot.Subaccounts) > 256 {
		return errors.New("Phoenix trader state is not bound to the configured wallet")
	}
	rawBalance, err := c.selectSubaccount(snapshot.Snapshot.Subaccounts, intent.Symbol, baseLots, opening)
	if err != nil {
		return err
	}
	if opening {
		expected, exact := units(collateral, big.NewRat(1, 1_000_000))
		if !exact || rawBalance <= 0 || uint64(rawBalance) != expected {
			return errors.New("Phoenix isolated USDC collateral differs from the approved amount")
		}
	}
	var view traderView
	if _, err := c.request(ctx, http.MethodGet, "/v1/view/trader/"+c.traderPDA, nil, nil, &view); err != nil {
		return err
	}
	if view.Authority != c.authority || view.Trader != c.traderPDA ||
		view.PDAIndex == nil || *view.PDAIndex != c.pdaIndex ||
		view.SubaccountIndex == nil || *view.SubaccountIndex != c.subaccountIndex ||
		view.Slot == 0 || !view.Capabilities.MarketOrder.Immediate ||
		view.Collateral.Decimals == nil || *view.Collateral.Decimals != 6 ||
		view.Collateral.Value.Value == nil || view.Collateral.Value.Value.Cmp(big.NewRat(rawBalance, 1)) != 0 {
		return errors.New("Phoenix isolated trader identity, capability or collateral changed during preflight")
	}
	if opening && (view.State != "active" || !view.Capabilities.RiskIncreasing.Immediate) {
		return errors.New("Phoenix isolated trader cannot increase risk")
	}
	if !opening && ((view.State != "active" && view.State != "reduceOnly") || !view.Capabilities.RiskReducing.Immediate) {
		return errors.New("Phoenix isolated trader cannot reduce risk")
	}
	return c.requireNoTWAP(ctx, index)
}

func (c *Client) selectSubaccount(accounts []traderSubaccount, symbol string, requestedLots uint64, opening bool) (int64, error) {
	seen := map[uint8]bool{}
	var configured *traderSubaccount
	var configuredBalance, preferredBalance int64
	var preferred uint8
	hasTargetRow := false
	hasPreferPosition := false
	for i := range accounts {
		account := &accounts[i]
		if account.Index == nil || seen[*account.Index] {
			return 0, errors.New("Phoenix trader snapshot has invalid or duplicate subaccounts")
		}
		index := *account.Index
		seen[index] = true
		balance, err := strconv.ParseInt(account.Collateral, 10, 64)
		if err != nil {
			return 0, errors.New("Phoenix trader snapshot has invalid raw collateral")
		}
		if len(account.Orders)+len(account.Splines)+len(account.Triggers)+len(account.Escrows) != 0 {
			return 0, errors.New("Phoenix trader has pending orders or other account changes")
		}
		if index == c.subaccountIndex {
			configured, configuredBalance = account, balance
		}
		containsSymbol := false
		for _, position := range account.Positions {
			if len(position.TakeProfit)+len(position.StopLoss)+len(position.ConditionalProfit)+len(position.ConditionalStopLoss) != 0 {
				return 0, errors.New("Phoenix trader position has execution triggers")
			}
			lots, err := strconv.ParseInt(position.BaseLots, 10, 64)
			if err != nil || !symbolPattern.MatchString(position.Symbol) {
				return 0, errors.New("Phoenix position quantity or identity is invalid")
			}
			if position.Symbol == symbol {
				if containsSymbol || index == 0 {
					return 0, errors.New("Phoenix target symbol already exists in cross margin or duplicate rows")
				}
				containsSymbol = true
			}
			if lots == 0 {
				continue
			}
			if opening || index != c.subaccountIndex || position.Symbol != symbol ||
				lots >= 0 || requestedLots > uint64(-(lots+1))+1 || hasTargetRow {
				return 0, errors.New("Phoenix trader position conflicts with the requested short operation")
			}
			hasTargetRow = true
		}
		if index == 0 {
			continue
		}
		// Match the official builder's child selection before it can return
		// any instructions: target-symbol row first, otherwise best-funded flat child.
		if containsSymbol && (!hasPreferPosition || index < preferred) {
			preferred, hasPreferPosition = index, true
		} else if !hasPreferPosition && len(account.Positions) == 0 &&
			(preferred == 0 || balance > preferredBalance || (balance == preferredBalance && index < preferred)) {
			preferred, preferredBalance = index, balance
		}
	}
	if !seen[0] || configured == nil || preferred != c.subaccountIndex || (!opening && !hasTargetRow) {
		return 0, errors.New("Phoenix configured isolated child is not the selected, registered target")
	}
	if configured.MarginError != "" {
		return 0, errors.New("Phoenix isolated child margin could not be calculated")
	}
	if locked := configured.LockedDeposit; locked != nil && locked.LockedQuoteLots != "0" {
		return 0, errors.New("Phoenix isolated child has contractual collateral locks")
	}
	for _, spot := range configured.SpotCollaterals {
		if spot.Balance != "0" {
			return 0, errors.New("Phoenix isolated child has unsupported non-USDC collateral")
		}
	}
	return configuredBalance, nil
}

func (c *Client) requireNoTWAP(ctx context.Context, index string) error {
	var snapshot struct {
		Authority string `json:"authority"`
		PDAIndex  *uint8 `json:"traderPdaIndex"`
		Slot      uint64 `json:"slot"`
		Accounts  []struct {
			Order *json.RawMessage `json:"order"`
		} `json:"accounts"`
	}
	if _, err := c.request(ctx, http.MethodGet, "/v1/trader/"+c.authority+"/twap",
		url.Values{"traderPdaIndex": {index}}, nil, &snapshot); err != nil {
		return err
	}
	if snapshot.Authority != c.authority || snapshot.PDAIndex == nil || *snapshot.PDAIndex != c.pdaIndex ||
		snapshot.Slot == 0 || snapshot.Accounts == nil {
		return errors.New("Phoenix TWAP state is not verified")
	}
	for _, account := range snapshot.Accounts {
		if account.Order != nil {
			return errors.New("Phoenix trader has a pending TWAP order")
		}
	}
	return nil
}
