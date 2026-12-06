package hyperliquid

import (
	"context"
	"errors"
	"strings"
	"time"
)

type Leverage struct {
	Type   string `json:"type"`
	Value  int    `json:"value"`
	RawUSD string `json:"rawUsd"`
}

func (l Leverage) valid() bool {
	return l.Value > 0 && l.Value <= 100 && (l.Type == "cross" || (l.Type == "isolated" && Decimal(l.RawUSD) != nil))
}

type MarginSummary struct {
	AccountValue    string `json:"accountValue"`
	TotalNotional   string `json:"totalNtlPos"`
	TotalRawUSD     string `json:"totalRawUsd"`
	TotalMarginUsed string `json:"totalMarginUsed"`
}

func (m MarginSummary) valid() bool {
	return Decimal(m.AccountValue) != nil && nonnegative(m.TotalNotional) && Decimal(m.TotalRawUSD) != nil && nonnegative(m.TotalMarginUsed)
}

type Account struct {
	MarginSummary              MarginSummary   `json:"marginSummary"`
	CrossMarginSummary         MarginSummary   `json:"crossMarginSummary"`
	CrossMaintenanceMarginUsed string          `json:"crossMaintenanceMarginUsed"`
	Withdrawable               string          `json:"withdrawable"`
	TimeMS                     int64           `json:"time"`
	AssetPositions             []AssetPosition `json:"assetPositions"`
}

type AssetPosition struct {
	Type     string   `json:"type"`
	Position Position `json:"position"`
}

type Position struct {
	Coin             string   `json:"coin"`
	Size             string   `json:"szi"`
	EntryPrice       string   `json:"entryPx"`
	LiquidationPrice string   `json:"liquidationPx"`
	MarginUsed       string   `json:"marginUsed"`
	PositionValue    string   `json:"positionValue"`
	Leverage         Leverage `json:"leverage"`
}

func (c *Client) Account(ctx context.Context, user, dex string) (Account, error) {
	if !validAddress(user) || (dex != "" && !dexPattern.MatchString(dex)) {
		return Account{}, errors.New("invalid Hyperliquid account scope")
	}
	var out Account
	if _, err := c.info(ctx, map[string]string{"type": "clearinghouseState", "user": strings.ToLower(user), "dex": dex}, &out); err != nil {
		return Account{}, err
	}
	if out.TimeMS <= 0 || !fresh(time.UnixMilli(out.TimeMS)) || !out.MarginSummary.valid() || !out.CrossMarginSummary.valid() ||
		!nonnegative(out.Withdrawable) || !nonnegative(out.CrossMaintenanceMarginUsed) || out.AssetPositions == nil || len(out.AssetPositions) > 1024 {
		return Account{}, errors.New("invalid or stale Hyperliquid account snapshot")
	}
	seen := make(map[string]bool, len(out.AssetPositions))
	for _, row := range out.AssetPositions {
		p, valid := row.Position, false
		if dex == "" {
			// Default DEX also has mixed-case symbols such as kBONK.
			valid = len(p.Coin) >= 1 && len(p.Coin) <= 16 && !strings.Contains(p.Coin, ":")
		} else {
			actual, ok := readDex(p.Coin)
			valid = ok && actual == dex
		}
		if !valid || seen[p.Coin] || row.Type != "oneWay" || Decimal(p.Size) == nil || !p.Leverage.valid() ||
			!nonnegative(p.MarginUsed) || !nonnegative(p.PositionValue) || (p.EntryPrice != "" && !positive(p.EntryPrice)) ||
			(p.LiquidationPrice != "" && !positive(p.LiquidationPrice)) {
			return Account{}, errors.New("invalid Hyperliquid position snapshot")
		}
		seen[p.Coin] = true
	}
	return out, nil
}

type ActiveAsset struct {
	User, Coin, MarkPrice           string
	Leverage                        Leverage
	MaxTradeSizes, AvailableToTrade [2]string
}

func (c *Client) ActiveAsset(ctx context.Context, user, coin string) (ActiveAsset, error) {
	if _, ok := readDex(coin); !ok || !validAddress(user) {
		return ActiveAsset{}, errors.New("invalid Hyperliquid active asset scope")
	}
	var wire struct {
		User             string   `json:"user"`
		Coin             string   `json:"coin"`
		MarkPrice        string   `json:"markPx"`
		Leverage         Leverage `json:"leverage"`
		MaxTradeSizes    []string `json:"maxTradeSzs"`
		AvailableToTrade []string `json:"availableToTrade"`
	}
	if _, err := c.info(ctx, map[string]string{"type": "activeAssetData", "user": strings.ToLower(user), "coin": coin}, &wire); err != nil {
		return ActiveAsset{}, err
	}
	if !strings.EqualFold(wire.User, user) || wire.Coin != coin || !positive(wire.MarkPrice) || !wire.Leverage.valid() ||
		len(wire.MaxTradeSizes) != 2 || len(wire.AvailableToTrade) != 2 {
		return ActiveAsset{}, errors.New("invalid Hyperliquid active asset snapshot")
	}
	for side := range 2 {
		if !nonnegative(wire.MaxTradeSizes[side]) || !nonnegative(wire.AvailableToTrade[side]) {
			return ActiveAsset{}, errors.New("invalid Hyperliquid active asset limits")
		}
	}
	return ActiveAsset{User: wire.User, Coin: wire.Coin, MarkPrice: wire.MarkPrice, Leverage: wire.Leverage,
		MaxTradeSizes: [2]string(wire.MaxTradeSizes), AvailableToTrade: [2]string(wire.AvailableToTrade)}, nil
}

type ExtraAgent struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	// Unix milliseconds. Zero means the exchange did not publish an expiry.
	ValidUntil int64 `json:"validUntil"`
}

func (c *Client) ExtraAgents(ctx context.Context, user string) ([]ExtraAgent, error) {
	if !validAddress(user) {
		return nil, errors.New("invalid Hyperliquid agent owner")
	}
	var out []ExtraAgent
	if _, err := c.info(ctx, map[string]string{"type": "extraAgents", "user": strings.ToLower(user)}, &out); err != nil {
		return nil, err
	}
	if out == nil || len(out) > 16 {
		return nil, errors.New("invalid Hyperliquid API wallet response")
	}
	seen := make(map[string]bool, len(out))
	for _, agent := range out {
		address := strings.ToLower(agent.Address)
		if !validAddress(agent.Address) || seen[address] || agent.ValidUntil < 0 || len(agent.Name) > 256 {
			return nil, errors.New("invalid Hyperliquid API wallet authorization")
		}
		seen[address] = true
	}
	return out, nil
}

type Role struct{ Role, Owner string }

func (c *Client) UserRole(ctx context.Context, user string) (Role, error) {
	if !validAddress(user) {
		return Role{}, errors.New("invalid Hyperliquid role address")
	}
	var wire struct {
		Role string `json:"role"`
		Data struct {
			User   string `json:"user"`
			Master string `json:"master"`
		} `json:"data"`
	}
	if _, err := c.info(ctx, map[string]string{"type": "userRole", "user": strings.ToLower(user)}, &wire); err != nil {
		return Role{}, err
	}
	out := Role{Role: wire.Role}
	switch out.Role {
	case "agent":
		out.Owner = wire.Data.User
	case "subAccount":
		out.Owner = wire.Data.Master
	case "missing", "user", "vault":
		return out, nil
	default:
		return Role{}, errors.New("unknown Hyperliquid account role")
	}
	if !validAddress(out.Owner) || strings.EqualFold(out.Owner, user) {
		return Role{}, errors.New("invalid Hyperliquid account role ownership")
	}
	return out, nil
}

func (c *Client) UserAbstraction(ctx context.Context, user string) (string, error) {
	if !validAddress(user) {
		return "", errors.New("invalid Hyperliquid abstraction account")
	}
	var mode string
	if _, err := c.info(ctx, map[string]string{"type": "userAbstraction", "user": strings.ToLower(user)}, &mode); err != nil {
		return "", err
	}
	switch mode {
	case "unifiedAccount", "portfolioMargin", "disabled", "default", "dexAbstraction":
		return mode, nil
	default:
		return "", errors.New("unknown Hyperliquid account abstraction")
	}
}

type SpotBalance struct {
	Coin  string  `json:"coin"`
	Token *uint32 `json:"token"`
	Total string  `json:"total"`
	Hold  string  `json:"hold"`
}

func (c *Client) SpotBalances(ctx context.Context, user string) ([]SpotBalance, error) {
	if !validAddress(user) {
		return nil, errors.New("invalid Hyperliquid spot balance account")
	}
	var out struct {
		Balances []SpotBalance `json:"balances"`
	}
	if _, err := c.info(ctx, map[string]string{"type": "spotClearinghouseState", "user": strings.ToLower(user)}, &out); err != nil {
		return nil, err
	}
	if out.Balances == nil || len(out.Balances) > 4096 {
		return nil, errors.New("invalid Hyperliquid spot balances")
	}
	seen := make(map[uint32]bool, len(out.Balances))
	for _, balance := range out.Balances {
		total, hold := Decimal(balance.Total), Decimal(balance.Hold)
		if balance.Token == nil || seen[*balance.Token] || balance.Coin == "" || total == nil || hold == nil ||
			hold.Sign() < 0 || (total.Sign() >= 0 && hold.Cmp(total) > 0) {
			return nil, errors.New("invalid Hyperliquid spot balance row")
		}
		seen[*balance.Token] = true
	}
	return out.Balances, nil
}

// BaseTakerFee returns the undiscounted perpetuals taker fee as a decimal
// fraction. HIP-3 growth and deployer adjustments apply to that base rate.
func (c *Client) BaseTakerFee(ctx context.Context, user string) (string, error) {
	if !validAddress(user) {
		return "", errors.New("invalid Hyperliquid fee account")
	}
	var wire struct {
		FeeSchedule struct {
			Cross string `json:"cross"`
		} `json:"feeSchedule"`
	}
	if _, err := c.info(ctx, map[string]string{"type": "userFees", "user": strings.ToLower(user)}, &wire); err != nil {
		return "", err
	}
	if !positive(wire.FeeSchedule.Cross) {
		return "", errors.New("Hyperliquid fee schedule lacks a positive perpetuals taker rate")
	}
	return wire.FeeSchedule.Cross, nil
}
