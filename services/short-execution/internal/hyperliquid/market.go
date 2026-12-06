package hyperliquid

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"time"
)

type Market struct {
	Coin, Dex, MarginMode, MarkPrice, OraclePrice, Funding string
	GrowthMode                                             string
	AssetID, CollateralToken                               uint32
	SizeDecimals, MaxLeverage, MarginTableID               int
	OnlyIsolated, Delisted                                 bool
	MarginTiers                                            []MarginTier
	ObservedAt                                             time.Time
}

type MarginTier struct {
	LowerBound  string `json:"lowerBound"`
	MaxLeverage int    `json:"maxLeverage"`
}

type marketMeta struct {
	CollateralToken *uint32 `json:"collateralToken"`
	Universe        []struct {
		Coin          string `json:"name"`
		SizeDecimals  *int   `json:"szDecimals"`
		MaxLeverage   int    `json:"maxLeverage"`
		MarginTableID int    `json:"marginTableId"`
		OnlyIsolated  bool   `json:"onlyIsolated"`
		Delisted      bool   `json:"isDelisted"`
		MarginMode    string `json:"marginMode"`
		GrowthMode    string `json:"growthMode"`
	} `json:"universe"`
	MarginTables [][]json.RawMessage `json:"marginTables"`
}

func (c *Client) Market(ctx context.Context, coin string) (Market, error) {
	dex, ok := readDex(coin)
	if !ok {
		return Market{}, errors.New("invalid Hyperliquid HIP-3 market")
	}
	var dexes []*struct {
		Name string `json:"name"`
	}
	if _, err := c.info(ctx, map[string]string{"type": "perpDexs"}, &dexes); err != nil {
		return Market{}, err
	}
	dexIdx := 0
	if len(dexes) < 2 || len(dexes) > 1024 || dexes[0] != nil {
		return Market{}, errors.New("invalid Hyperliquid HIP-3 dex metadata")
	}
	for i, row := range dexes[1:] {
		if row != nil && row.Name == dex {
			if dexIdx != 0 {
				return Market{}, errors.New("duplicate Hyperliquid HIP-3 dex")
			}
			dexIdx = i + 1
		}
	}
	if dexIdx == 0 {
		return Market{}, errors.New("Hyperliquid HIP-3 dex unavailable")
	}
	var wire []json.RawMessage
	observed, err := c.info(ctx, map[string]string{"type": "metaAndAssetCtxs", "dex": dex}, &wire)
	if err != nil {
		return Market{}, err
	}
	var meta marketMeta
	var contexts []struct {
		Mark    string `json:"markPx"`
		Oracle  string `json:"oraclePx"`
		Funding string `json:"funding"`
	}
	if len(wire) != 2 || json.Unmarshal(wire[0], &meta) != nil || json.Unmarshal(wire[1], &contexts) != nil ||
		meta.CollateralToken == nil || len(meta.Universe) != len(contexts) || len(meta.Universe) >= 10000 {
		return Market{}, errors.New("invalid Hyperliquid HIP-3 market metadata")
	}
	var out Market
	for i, row := range meta.Universe {
		if row.Coin != coin {
			continue
		}
		if out.Coin != "" || row.SizeDecimals == nil || *row.SizeDecimals < 0 || *row.SizeDecimals > 6 ||
			row.MaxLeverage < 1 || row.MaxLeverage > 100 || row.MarginTableID < 1 {
			return Market{}, errors.New("invalid Hyperliquid HIP-3 market identity or precision")
		}
		quotes := contexts[i]
		if !positive(quotes.Mark) || !positive(quotes.Oracle) || Decimal(quotes.Funding) == nil {
			return Market{}, errors.New("Hyperliquid market context is incomplete")
		}
		tiers, err := marginTiers(meta.MarginTables, row.MarginTableID, row.MaxLeverage)
		if err != nil {
			return Market{}, err
		}
		out = Market{
			Coin: coin, Dex: dex, AssetID: uint32(100_000 + 10_000*dexIdx + i), SizeDecimals: *row.SizeDecimals,
			MaxLeverage: row.MaxLeverage, MarginTableID: row.MarginTableID, CollateralToken: *meta.CollateralToken,
			OnlyIsolated: row.OnlyIsolated, Delisted: row.Delisted, MarginMode: row.MarginMode, GrowthMode: row.GrowthMode, MarginTiers: tiers,
			MarkPrice: quotes.Mark, OraclePrice: quotes.Oracle, Funding: quotes.Funding, ObservedAt: observed,
		}
	}
	if out.Coin == "" {
		return Market{}, errors.New("Hyperliquid HIP-3 market unavailable")
	}
	return out, nil
}

func marginTiers(tables [][]json.RawMessage, id, maxLeverage int) ([]MarginTier, error) {
	var selected []MarginTier
	for _, entry := range tables {
		var entryID int
		if len(entry) != 2 || json.Unmarshal(entry[0], &entryID) != nil || entryID <= 0 {
			return nil, errors.New("invalid Hyperliquid margin table metadata")
		}
		if entryID != id {
			continue
		}
		var table struct {
			Tiers []MarginTier `json:"marginTiers"`
		}
		if selected != nil || json.Unmarshal(entry[1], &table) != nil || len(table.Tiers) == 0 || len(table.Tiers) > 128 {
			return nil, errors.New("invalid Hyperliquid margin table")
		}
		selected = table.Tiers
	}
	if selected == nil && id < 50 && id == maxLeverage {
		selected = []MarginTier{{LowerBound: "0", MaxLeverage: maxLeverage}}
	}
	if len(selected) == 0 {
		return nil, errors.New("Hyperliquid market margin table is unavailable")
	}
	var previous *big.Rat
	var previousLeverage int
	for _, tier := range selected {
		bound := Decimal(tier.LowerBound)
		if bound == nil || tier.MaxLeverage < 1 || (previous == nil && (bound.Sign() != 0 || tier.MaxLeverage != maxLeverage)) ||
			(previous != nil && (bound.Cmp(previous) <= 0 || tier.MaxLeverage > previousLeverage)) {
			return nil, errors.New("invalid Hyperliquid market margin tier")
		}
		previous, previousLeverage = bound, tier.MaxLeverage
	}
	return selected, nil
}

type Book struct {
	Coin       string
	TimeMS     int64
	Bids, Asks []Level
}

type Level struct {
	Price  string `json:"px"`
	Size   string `json:"sz"`
	Orders int    `json:"n"`
}

func (c *Client) Book(ctx context.Context, coin string) (Book, error) {
	if _, ok := readDex(coin); !ok {
		return Book{}, errors.New("invalid Hyperliquid book identity")
	}
	var wire struct {
		Coin   string    `json:"coin"`
		Time   int64     `json:"time"`
		Levels [][]Level `json:"levels"`
	}
	if _, err := c.info(ctx, map[string]string{"type": "l2Book", "coin": coin}, &wire); err != nil {
		return Book{}, err
	}
	if wire.Coin != coin || wire.Time <= 0 || !fresh(time.UnixMilli(wire.Time)) || len(wire.Levels) != 2 ||
		!validLevels(wire.Levels[0], true) || !validLevels(wire.Levels[1], false) ||
		Decimal(wire.Levels[0][0].Price).Cmp(Decimal(wire.Levels[1][0].Price)) >= 0 {
		return Book{}, errors.New("invalid or stale Hyperliquid L2 book")
	}
	return Book{Coin: coin, TimeMS: wire.Time, Bids: wire.Levels[0], Asks: wire.Levels[1]}, nil
}

func validLevels(rows []Level, buy bool) bool {
	if len(rows) == 0 || len(rows) > 20 {
		return false
	}
	var previous *big.Rat
	for _, row := range rows {
		p := Decimal(row.Price)
		if p == nil || p.Sign() <= 0 || !positive(row.Size) || row.Orders <= 0 {
			return false
		}
		if previous != nil {
			cmp := p.Cmp(previous)
			if (buy && cmp >= 0) || (!buy && cmp <= 0) {
				return false
			}
		}
		previous = p
	}
	return true
}
