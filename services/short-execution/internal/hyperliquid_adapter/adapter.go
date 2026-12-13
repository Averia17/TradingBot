// Package hyperliquid_adapter executes Trade[XYZ] equity perps for a Phantom EVM account.
package hyperliquid_adapter

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"strings"
	"time"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/hyperliquid"
)

const (
	Venue = "hyperliquid"
	dex   = "xyz"
)

type Market struct {
	AssetID     uint32 `json:"asset_id"`
	MaxQuantity string `json:"max_quantity,omitempty"`
}

type Config struct {
	PhantomAddress          string            `json:"phantom_address"`
	AgentAddress            string            `json:"agent_address"`
	MaxCollateralUSDC       string            `json:"max_collateral_usdc,omitempty"`
	MaxLeverage             int               `json:"max_leverage"`
	MaxTakerFeeBPS          int               `json:"max_taker_fee_bps"`
	MinLiquidationBufferBPS int               `json:"min_liquidation_buffer_bps"`
	Markets                 map[string]Market `json:"markets"`
}

type LiveConfig struct {
	Adapter            string `json:"adapter"`
	AutomationApproved bool   `json:"venue_automation_approved"`
	Hyperliquid        Config `json:"hyperliquid"`
}

type Adapter struct {
	client     *hyperliquid.Client
	config     Config
	collateral *big.Rat
}

func New(ctx context.Context, config Config, client *hyperliquid.Client) (*Adapter, error) {
	if client == nil {
		return nil, errors.New("Hyperliquid client is required")
	}
	a, err := configured(config)
	if err != nil {
		return nil, err
	}
	a.client = client
	if err := a.authorized(ctx, time.Now()); err != nil {
		return nil, err
	}
	return a, nil
}

func configured(config Config) (*Adapter, error) {
	collateral := positive(config.MaxCollateralUSDC)
	if !address(config.PhantomAddress) || !address(config.AgentAddress) ||
		strings.EqualFold(config.PhantomAddress, config.AgentAddress) || (config.MaxCollateralUSDC != "" && collateral == nil) ||
		config.MaxLeverage < 1 || config.MaxLeverage > 100 || config.MaxTakerFeeBPS < 1 || config.MaxTakerFeeBPS > 100 ||
		config.MinLiquidationBufferBPS < 1 || config.MinLiquidationBufferBPS > 10_000 ||
		len(config.Markets) < 1 || len(config.Markets) > 16 {
		return nil, errors.New("invalid Hyperliquid owner policy")
	}
	for _, market := range config.Markets {
		if market.AssetID < 110_000 || (market.MaxQuantity != "" && positive(market.MaxQuantity) == nil) {
			return nil, errors.New("invalid Hyperliquid market policy")
		}
	}
	config.PhantomAddress = strings.ToLower(config.PhantomAddress)
	config.AgentAddress = strings.ToLower(config.AgentAddress)
	return &Adapter{config: config, collateral: collateral}, nil
}

func address(value string) bool {
	raw, found := strings.CutPrefix(value, "0x")
	decoded, err := hex.DecodeString(raw)
	return found && err == nil && len(decoded) == 20 && strings.Trim(raw, "0") != ""
}

func (*Adapter) Venue() string   { return Venue }
func (a *Adapter) Scope() string { return Venue + "-" + a.config.PhantomAddress }

func (a *Adapter) CheckDelegation(ctx context.Context) error { return a.authorized(ctx, time.Now()) }

func (a *Adapter) authorized(ctx context.Context, until time.Time) error {
	role, err := a.client.UserRole(ctx, a.config.AgentAddress)
	if err != nil {
		return err
	}
	if role.Role != "agent" || !strings.EqualFold(role.Owner, a.config.PhantomAddress) {
		return execution.ErrVenueDelegation
	}
	agents, err := a.client.ExtraAgents(ctx, a.config.PhantomAddress)
	if err != nil {
		return err
	}
	for _, agent := range agents {
		if strings.EqualFold(agent.Address, a.config.AgentAddress) && agent.Name != "" && agent.ValidUntil > until.UnixMilli() {
			return nil
		}
	}
	return execution.ErrVenueDelegation
}

func (a *Adapter) order(intent execution.Intent) (hyperliquid.OrderAction, error) {
	market, ok := a.config.Markets[intent.Symbol]
	quantity, collateral := positive(intent.Quantity), execution.Amount(intent.CollateralUSDC)
	maxQuantity := positive(market.MaxQuantity)
	if intent.Venue != Venue || intent.MarketID != dex+":"+intent.Symbol || !ok ||
		quantity == nil || (maxQuantity != nil && quantity.Cmp(maxQuantity) > 0) ||
		collateral == nil || (a.collateral != nil && collateral.Cmp(a.collateral) > 0) || intent.Leverage > a.config.MaxLeverage {
		return hyperliquid.OrderAction{}, errors.New("Hyperliquid intent is outside the owner policy")
	}
	closeShort := intent.Action == execution.CloseShort
	return hyperliquid.OrderAction{
		Type: "order", Grouping: "na",
		Orders: []hyperliquid.OrderRequest{{
			Asset: market.AssetID, IsBuy: closeShort, ReduceOnly: closeShort,
			Price: canonicalAmount(intent.LimitPriceUSD), Size: canonicalAmount(intent.Quantity),
			Type: hyperliquid.OrderType{Limit: hyperliquid.LimitOrderType{TIF: "Ioc"}},
		}},
	}, nil
}

func canonicalAmount(value string) string {
	if strings.Contains(value, ".") {
		return strings.TrimSuffix(strings.TrimRight(value, "0"), ".")
	}
	return value
}

func positive(raw string) *big.Rat {
	number := execution.Amount(raw)
	if number == nil || number.Sign() <= 0 {
		return nil
	}
	return number
}
