package phoenix_market

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"time"
)

type Level struct {
	PriceUSD string `json:"price_usd"`
	Quantity string `json:"quantity"`
}

type LeverageTier struct {
	MaxSizeBaseLots uint64 `json:"max_size_base_lots"`
	MaxLeverage     int    `json:"max_leverage"`
}

type Snapshot struct {
	Symbol                 string         `json:"symbol"`
	MarketPubkey           string         `json:"market_pubkey"`
	Slot                   uint64         `json:"slot"`
	ObservedAt             time.Time      `json:"observed_at"`
	AvailableAt            time.Time      `json:"available_at"`
	ExternalSessionUntil   time.Time      `json:"external_session_until"`
	MarkUSD                string         `json:"mark_usd"`
	IndexUSD               string         `json:"index_usd"`
	TickUSD                string         `json:"tick_usd"`
	TakerFeeRate           string         `json:"taker_fee_rate"`
	MakerFeeRate           string         `json:"maker_fee_rate"`
	CurrentFundingPct      string         `json:"current_funding_pct"`
	MaxFundingPct          string         `json:"max_funding_pct"`
	MaintenanceFactorBPS   string         `json:"maintenance_factor_bps"`
	Bids                   []Level        `json:"bids"`
	Asks                   []Level        `json:"asks"`
	BaseLotDecimals        int            `json:"base_lot_decimals"`
	MaxLeverage            int            `json:"max_leverage"`
	LeverageTiers          []LeverageTier `json:"leverage_tiers"`
	IsolatedOnly           bool           `json:"isolated_only"`
	ExchangeGated          bool           `json:"exchange_gated"`
	FundingIntervalSeconds int            `json:"funding_interval_seconds"`
	SHA256                 string         `json:"sha256"`
	Sources                []Source       `json:"sources"`
}

type exchangeStatus struct {
	Active       bool   `json:"active"`
	RunningState string `json:"runningState"`
	Gated        *bool  `json:"gated"`
}

type marketConfig struct {
	Symbol          string      `json:"symbol"`
	MarketPubkey    string      `json:"marketPubkey"`
	Status          string      `json:"marketStatus"`
	TickSize        uintText    `json:"tickSize"`
	BaseLotDecimals *int        `json:"baseLotsDecimals"`
	TakerFee        decimalText `json:"takerFee"`
	MakerFee        decimalText `json:"makerFee"`
	IsolatedOnly    *bool       `json:"isolatedOnly"`
	LeverageTiers   []struct {
		MaxSizeBaseLots uintText    `json:"maxSizeBaseLots"`
		MaxLeverage     decimalText `json:"maxLeverage"`
	} `json:"leverageTiers"`
	RiskFactors struct {
		MaintenanceBPS decimalText `json:"maintenanceBps"`
		MaintenancePct decimalText `json:"maintenance"`
	} `json:"riskFactors"`
	FundingIntervalSeconds int         `json:"fundingIntervalSeconds"`
	MaxFundingPct          decimalText `json:"maxFundingRatePerIntervalPercentage"`
	Commodity              struct {
		IsCommodity bool   `json:"isCommodity"`
		AfterHours  *bool  `json:"isAfterHours"`
		Reopening   bool   `json:"isReopen"`
		Status      string `json:"status"`
	} `json:"commodityMetadata"`
	Metadata struct {
		Class    string `json:"assetClass"`
		Calendar struct {
			ID string `json:"id"`
		} `json:"calendar"`
	} `json:"metadata"`
}

type book struct {
	Symbol string          `json:"symbol"`
	Slot   uintText        `json:"slot"`
	Bids   [][]decimalText `json:"bids"`
	Asks   [][]decimalText `json:"asks"`
}

type marketStats struct {
	Symbol      string      `json:"symbol"`
	Timestamp   uintText    `json:"timestamp_ms"`
	Mark        decimalText `json:"mark_price"`
	Index       decimalText `json:"oracle_price"`
	FundingRate decimalText `json:"current_funding_rate"`
}

type marketCalendar struct {
	Symbol       string    `json:"market"`
	ID           string    `json:"marketCalendarId"`
	LoadedAt     time.Time `json:"loadedAt"`
	CurrentState string    `json:"currentState"`
	NextState    string    `json:"nextMarketState"`
	NextAt       time.Time `json:"utcNextTransition"`
}

var publicKey = regexp.MustCompile(`^[1-9A-HJ-NP-Za-km-z]{32,44}$`)

func (c *Client) Fetch(ctx context.Context, symbol string) (Snapshot, error) {
	if !symbolPattern.MatchString(symbol) {
		return Snapshot{}, errors.New("invalid Phoenix market symbol")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var (
		status   exchangeStatus
		config   marketConfig
		l2       book
		stats    marketStats
		calendar marketCalendar
	)
	paths := []struct {
		path string
		dst  any
	}{
		{"/v1/view/exchange/status", &status},
		{"/v1/view/exchange/market/" + symbol, &config},
		{"/v1/view/orderbook/" + symbol, &l2},
		{"/v1/market/" + symbol + "/stats/latest", &stats},
		{"/v1/market/" + symbol + "/next-market-calendar-transition", &calendar},
	}
	snapshot := Snapshot{Symbol: symbol, Sources: make([]Source, 0, len(paths))}
	for _, spec := range paths {
		source, err := c.get(ctx, spec.path, spec.dst)
		if err != nil {
			return Snapshot{}, err
		}
		snapshot.Sources = append(snapshot.Sources, source)
	}
	if !status.Active || status.RunningState != "active" || status.Gated == nil {
		return Snapshot{}, errors.New("Phoenix exchange is not active")
	}
	snapshot.ExchangeGated = *status.Gated
	snapshot.AvailableAt = snapshot.Sources[len(snapshot.Sources)-1].ReceivedAt
	for _, source := range snapshot.Sources {
		if !fresh(source.ServerTime, snapshot.AvailableAt, maxHTTPAge) {
			return Snapshot{}, errors.New("Phoenix HTTP observation expired during collection")
		}
	}
	if err := snapshot.withConfig(config); err != nil {
		return Snapshot{}, err
	}
	if calendar.Symbol != symbol || calendar.ID == "" || calendar.ID != config.Metadata.Calendar.ID ||
		calendar.CurrentState != "open" || calendar.NextState != "afterHours" ||
		calendar.LoadedAt.IsZero() || calendar.LoadedAt.After(snapshot.AvailableAt) ||
		!calendar.NextAt.After(snapshot.AvailableAt) {
		return Snapshot{}, errors.New("Phoenix external equity session is not verified")
	}
	snapshot.ExternalSessionUntil = calendar.NextAt.UTC()
	if err := snapshot.withBook(l2, stats); err != nil {
		return Snapshot{}, err
	}
	evidence, err := json.Marshal(snapshot.Sources)
	if err != nil {
		return Snapshot{}, fmt.Errorf("encode Phoenix observation evidence: %w", err)
	}
	snapshot.SHA256 = fmt.Sprintf("%x", sha256.Sum256(evidence))
	return snapshot, nil
}

func (s *Snapshot) withConfig(config marketConfig) error {
	if config.Symbol != s.Symbol || !publicKey.MatchString(config.MarketPubkey) ||
		config.Status != "active" || config.Metadata.Class != "equities" ||
		!config.Commodity.IsCommodity || config.Commodity.AfterHours == nil || *config.Commodity.AfterHours ||
		config.Commodity.Reopening || config.Commodity.Status != "active" {
		return errors.New("Phoenix market is not a verified active equity contract")
	}
	if config.BaseLotDecimals == nil || *config.BaseLotDecimals < 0 || *config.BaseLotDecimals > 8 ||
		config.TickSize == 0 || config.IsolatedOnly == nil || !config.TakerFee.nonnegative() ||
		!config.MakerFee.nonnegative() || config.TakerFee.value.Cmp(big.NewRat(1, 1)) >= 0 ||
		config.MakerFee.value.Cmp(config.TakerFee.value) > 0 ||
		config.FundingIntervalSeconds < 1 || config.FundingIntervalSeconds > 86400 ||
		!config.MaxFundingPct.positive() || config.MaxFundingPct.value.Cmp(big.NewRat(100, 1)) > 0 {
		return errors.New("Phoenix market fees or units are unsupported")
	}
	maintenance, err := maintenanceFactor(config.RiskFactors.MaintenanceBPS, config.RiskFactors.MaintenancePct)
	if err != nil {
		return err
	}
	if len(config.LeverageTiers) == 0 || len(config.LeverageTiers) > 16 {
		return errors.New("Phoenix market leverage tiers are missing")
	}
	var previous uint64
	for _, source := range config.LeverageTiers {
		maxSize := uint64(source.MaxSizeBaseLots)
		if maxSize <= previous || !source.MaxLeverage.positive() || source.MaxLeverage.value.Cmp(big.NewRat(100, 1)) > 0 {
			return errors.New("Phoenix market leverage tier is invalid")
		}
		leverage := new(big.Int).Quo(source.MaxLeverage.value.Num(), source.MaxLeverage.value.Denom()).Int64()
		if leverage < 1 || (len(s.LeverageTiers) != 0 && leverage > int64(s.LeverageTiers[len(s.LeverageTiers)-1].MaxLeverage)) {
			return errors.New("Phoenix market leverage tiers are not ordered")
		}
		s.LeverageTiers = append(s.LeverageTiers, LeverageTier{MaxSizeBaseLots: maxSize, MaxLeverage: int(leverage)})
		previous = maxSize
	}
	s.MarketPubkey, s.BaseLotDecimals, s.MaxLeverage = config.MarketPubkey, *config.BaseLotDecimals, s.LeverageTiers[0].MaxLeverage
	s.IsolatedOnly, s.MaintenanceFactorBPS, s.FundingIntervalSeconds = *config.IsolatedOnly, maintenance, config.FundingIntervalSeconds
	s.TakerFeeRate, s.MakerFeeRate, s.MaxFundingPct = config.TakerFee.String(), config.MakerFee.String(), config.MaxFundingPct.String()
	baseScale := new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(s.BaseLotDecimals)), nil)
	tickLots := new(big.Int).Mul(new(big.Int).SetUint64(uint64(config.TickSize)), baseScale)
	s.TickUSD = formatDecimal(new(big.Rat).SetFrac(tickLots, big.NewInt(1_000_000)), 6)
	return nil
}

func maintenanceFactor(bps, percent decimalText) (string, error) {
	value := bps.value
	if percent.value != nil {
		fromPercent := new(big.Rat).Mul(percent.value, big.NewRat(100, 1))
		if value != nil && value.Cmp(fromPercent) != 0 {
			return "", errors.New("Phoenix maintenance margin units disagree")
		}
		value = fromPercent
	}
	if value == nil || !value.IsInt() || value.Sign() <= 0 || value.Cmp(big.NewRat(10_000, 1)) > 0 {
		return "", errors.New("Phoenix maintenance margin factor is invalid")
	}
	return value.Num().String(), nil
}

func (s *Snapshot) withBook(l2 book, stats marketStats) error {
	if l2.Symbol != s.Symbol || stats.Symbol != s.Symbol || l2.Slot == 0 ||
		!stats.Mark.positive() || !stats.Index.positive() || stats.FundingRate.value == nil ||
		stats.Timestamp == 0 || uint64(stats.Timestamp) > 253402300799999 {
		return errors.New("Phoenix market prices or funding are unavailable")
	}
	markTime := time.UnixMilli(int64(stats.Timestamp)).UTC()
	bookTime := s.Sources[2].ServerTime
	if !fresh(markTime, s.AvailableAt, maxHTTPAge) {
		return errors.New("Phoenix market statistics are stale")
	}
	s.ObservedAt = markTime
	if bookTime.Before(markTime) {
		s.ObservedAt = bookTime
	}
	bids, err := levels(l2.Bids, true)
	if err != nil {
		return err
	}
	asks, err := levels(l2.Asks, false)
	if err != nil {
		return err
	}
	if l2.Bids[0][0].value.Cmp(l2.Asks[0][0].value) > 0 {
		return errors.New("Phoenix orderbook is crossed")
	}
	s.Bids, s.Asks, s.Slot = bids, asks, uint64(l2.Slot)
	s.MarkUSD, s.IndexUSD, s.CurrentFundingPct = stats.Mark.String(), stats.Index.String(), stats.FundingRate.String()
	return nil
}

func levels(raw [][]decimalText, bid bool) ([]Level, error) {
	if len(raw) == 0 || len(raw) > 4096 {
		return nil, errors.New("Phoenix orderbook depth is unavailable")
	}
	levels := make([]Level, 0, len(raw))
	var previous *big.Rat
	for _, tuple := range raw {
		if len(tuple) != 2 || !tuple[0].positive() || !tuple[1].positive() {
			return nil, errors.New("Phoenix orderbook level is invalid")
		}
		price, quantity := tuple[0], tuple[1]
		if previous != nil {
			comparison := price.value.Cmp(previous)
			if (bid && comparison >= 0) || (!bid && comparison <= 0) {
				return nil, errors.New("Phoenix orderbook levels are not ordered")
			}
		}
		levels = append(levels, Level{PriceUSD: price.String(), Quantity: quantity.String()})
		previous = price.value
	}
	return levels, nil
}
