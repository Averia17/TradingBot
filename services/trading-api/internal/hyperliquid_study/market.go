package hyperliquid_study

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"time"
)

const infoEndpoint = "https://api.hyperliquid.xyz/info"

var symbolPattern = regexp.MustCompile(`^[A-Z][A-Z0-9.-]{0,15}$`)

type Snapshot struct {
	MarketID       string
	ObservedAt     time.Time
	AvailableAt    time.Time
	SHA256         string
	MarkUSD        string
	OracleUSD      string
	HourlyFunding  string
	MaxLeverage    int
	SizeDecimals   int
	StrictIsolated bool
	Bids           []Level
	Asks           []Level
}

type Level struct {
	PriceUSD string `json:"px"`
	Quantity string `json:"sz"`
}

type metadata struct {
	CollateralToken *int `json:"collateralToken"`
	Universe        []struct {
		Name          string `json:"name"`
		MaxLeverage   int    `json:"maxLeverage"`
		MarginTableID int    `json:"marginTableId"`
		SizeDecimals  *int   `json:"szDecimals"`
		MarginMode    string `json:"marginMode"`
		OnlyIsolated  bool   `json:"onlyIsolated"`
		Delisted      bool   `json:"isDelisted"`
	} `json:"universe"`
}

type assetContext struct {
	MarkUSD       string `json:"markPx"`
	OracleUSD     string `json:"oraclePx"`
	HourlyFunding string `json:"funding"`
}

type orderBook struct {
	Coin   string    `json:"coin"`
	Time   int64     `json:"time"`
	Levels [][]Level `json:"levels"`
}

// Fetch reads public Hyperliquid information. This client has no order endpoints or credentials.
func Fetch(ctx context.Context, symbol string) (Snapshot, error) {
	if !symbolPattern.MatchString(symbol) {
		return Snapshot{}, errors.New("invalid Hyperliquid research symbol")
	}
	marketID := "xyz:" + symbol
	client := &http.Client{Timeout: 8 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	rawMeta, metaAt, err := info(ctx, client, map[string]string{"type": "metaAndAssetCtxs", "dex": "xyz"})
	if err != nil {
		return Snapshot{}, err
	}
	rawBook, bookAt, err := info(ctx, client, map[string]string{"type": "l2Book", "coin": marketID})
	if err != nil {
		return Snapshot{}, err
	}
	return readSnapshot(marketID, rawMeta, rawBook, metaAt, bookAt, time.Now().UTC())
}

func info(ctx context.Context, client *http.Client, body map[string]string) ([]byte, time.Time, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, time.Time{}, errors.New("encode Hyperliquid public query")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, infoEndpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, time.Time{}, errors.New("construct Hyperliquid public query")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	response, err := client.Do(req)
	if err != nil {
		return nil, time.Time{}, errors.New("Hyperliquid public information unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, time.Time{}, fmt.Errorf("Hyperliquid public information returned HTTP %d", response.StatusCode)
	}
	stamp, err := http.ParseTime(response.Header.Get("Date"))
	if err != nil {
		return nil, time.Time{}, errors.New("Hyperliquid response is missing observation time")
	}
	if rawAge := response.Header.Get("Age"); rawAge != "" {
		age, err := strconv.Atoi(rawAge)
		if err != nil || age < 0 || age > 5 {
			return nil, time.Time{}, errors.New("Hyperliquid response is cached past its age limit")
		}
		stamp = stamp.Add(-time.Duration(age) * time.Second)
	}
	const byteLimit = 256 << 10
	payload, err := io.ReadAll(io.LimitReader(response.Body, byteLimit+1))
	if err != nil || len(payload) > byteLimit {
		return nil, time.Time{}, errors.New("read bounded Hyperliquid public response")
	}
	return payload, stamp, nil
}

func readSnapshot(marketID string, rawMeta, rawBook []byte, metaAt, bookAt, availableAt time.Time) (Snapshot, error) {
	var pair []json.RawMessage
	var book orderBook
	var meta metadata
	var assets []assetContext
	if json.Unmarshal(rawMeta, &pair) != nil || len(pair) != 2 || json.Unmarshal(pair[0], &meta) != nil ||
		json.Unmarshal(pair[1], &assets) != nil || len(assets) != len(meta.Universe) ||
		json.Unmarshal(rawBook, &book) != nil || book.Coin != marketID || len(book.Levels) != 2 ||
		book.Time <= 0 || meta.CollateralToken == nil || *meta.CollateralToken != 0 {
		return Snapshot{}, errors.New("invalid Hyperliquid USDC market response")
	}
	var out Snapshot
	for index, market := range meta.Universe {
		if market.Name != marketID {
			continue
		}
		if out.MarketID != "" || market.Delisted || market.SizeDecimals == nil ||
			*market.SizeDecimals < 0 || *market.SizeDecimals > 6 ||
			market.MaxLeverage < 1 || market.MaxLeverage >= 50 || market.MarginTableID != market.MaxLeverage {
			return Snapshot{}, errors.New("Hyperliquid market has unsupported leverage, lot size, or status")
		}
		switch market.MarginMode {
		case "", "cross", "normal", "strictIsolated", "noCross":
		default:
			return Snapshot{}, errors.New("unsupported Hyperliquid margin mode")
		}
		asset := assets[index]
		out = Snapshot{
			MarketID: marketID, MarkUSD: asset.MarkUSD, OracleUSD: asset.OracleUSD, HourlyFunding: asset.HourlyFunding,
			MaxLeverage: market.MaxLeverage, SizeDecimals: *market.SizeDecimals, StrictIsolated: market.MarginMode == "strictIsolated" || market.OnlyIsolated,
			Bids: book.Levels[0], Asks: book.Levels[1],
		}
	}
	bookTime := time.UnixMilli(book.Time).UTC()
	if out.MarketID == "" || metaAt.After(availableAt) || bookAt.After(availableAt) || bookTime.After(availableAt) ||
		availableAt.Sub(metaAt) > 30*time.Second || availableAt.Sub(bookAt) > 30*time.Second ||
		availableAt.Sub(bookTime) > 30*time.Second {
		return Snapshot{}, errors.New("Hyperliquid market is missing or stale")
	}
	out.ObservedAt = earliest(earliest(metaAt, bookAt), bookTime)
	out.AvailableAt = availableAt
	hash := sha256.New()
	fmt.Fprintf(hash, "tradingbot:hyperliquid-public-market:v1\x00%s\x00%s\x00%s\x00", marketID, metaAt.Format(time.RFC3339Nano), bookAt.Format(time.RFC3339Nano))
	hash.Write(rawMeta)
	hash.Write([]byte{0})
	hash.Write(rawBook)
	out.SHA256 = fmt.Sprintf("%x", hash.Sum(nil))
	return out, nil
}

func earliest(left, right time.Time) time.Time {
	if left.Before(right) {
		return left
	}
	return right
}
