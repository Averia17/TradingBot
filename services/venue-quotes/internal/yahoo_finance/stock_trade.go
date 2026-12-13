// Package yahoo_finance reads the source's timestamped regular-session mark.
package yahoo_finance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"time"
)

const origin = "https://query1.finance.yahoo.com"
const maxChartBody = 256 << 10

var (
	ErrUnavailable = errors.New("Yahoo regular-session trade unavailable")
	ErrRateLimited = errors.New("Yahoo regular-session trade rate limited")
	tickerPattern  = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,15}$`)
	pricePattern   = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,11})(?:\.[0-9]{1,16})?$`)
)

type StockTrade struct {
	Provider   string    `json:"provider"`
	Symbol     string    `json:"symbol"`
	PriceUSD   string    `json:"price_usd"`
	TradeAt    time.Time `json:"trade_at"`
	ObservedAt time.Time `json:"observed_at"`
}

type Client struct {
	http *http.Client
}

func New() *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxResponseHeaderBytes = 16 << 10
	return NewWithTransport(transport)
}

func NewWithTransport(transport http.RoundTripper) *Client {
	return &Client{http: &http.Client{Transport: transport, Timeout: 4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (client *Client) CloseIdleConnections() { client.http.CloseIdleConnections() }

func (client *Client) RegularTrade(ctx context.Context, symbol string) (StockTrade, error) {
	if !tickerPattern.MatchString(symbol) {
		return StockTrade{}, ErrUnavailable
	}
	ticker := symbol
	if symbol == "BRK.B" {
		ticker = "BRK-B"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		origin+"/v8/finance/chart/"+ticker+"?interval=1m&range=1d&includePrePost=false", nil)
	if err != nil {
		return StockTrade{}, ErrUnavailable
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("User-Agent", "TradingBot-MarketObserver/1.0")
	resp, err := client.http.Do(req)
	if err != nil {
		return StockTrade{}, ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusTooManyRequests {
		return StockTrade{}, ErrRateLimited
	}
	if resp.StatusCode != http.StatusOK {
		return StockTrade{}, ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxChartBody+1))
	if err != nil || len(data) > maxChartBody {
		return StockTrade{}, ErrUnavailable
	}
	var response struct {
		Chart struct {
			Error  *json.RawMessage `json:"error"`
			Result []struct {
				Meta struct {
					Symbol   string          `json:"symbol"`
					Currency string          `json:"currency"`
					Kind     string          `json:"instrumentType"`
					Price    json.RawMessage `json:"regularMarketPrice"`
					Unix     int64           `json:"regularMarketTime"`
				} `json:"meta"`
			} `json:"result"`
		} `json:"chart"`
	}
	if json.Unmarshal(data, &response) != nil || response.Chart.Error != nil || len(response.Chart.Result) != 1 {
		return StockTrade{}, ErrUnavailable
	}
	meta := response.Chart.Result[0].Meta
	observed, traded := time.Now().UTC(), time.Unix(meta.Unix, 0).UTC()
	price := string(meta.Price)
	if meta.Symbol != ticker || meta.Currency != "USD" || meta.Kind != "EQUITY" || meta.Unix <= 0 ||
		traded.After(observed) || !pricePattern.MatchString(price) {
		return StockTrade{}, ErrUnavailable
	}
	return StockTrade{Provider: "yahoo-finance", Symbol: symbol, PriceUSD: price, TradeAt: traded, ObservedAt: observed}, nil
}
