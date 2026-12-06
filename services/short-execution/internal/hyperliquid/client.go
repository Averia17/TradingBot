// Package hyperliquid accesses Hyperliquid mainnet's public info and exchange API.
package hyperliquid

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"tradingbot/short-execution/internal/execution"
)

const (
	origin           = "https://api.hyperliquid.xyz"
	maxResponseBytes = 2 << 20
	maxSnapshotAge   = 20 * time.Second
	maxClockLead     = 2 * time.Second
)

var (
	addressPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	dexPattern     = regexp.MustCompile(`^[a-z][a-z0-9]{1,3}$`)
	coinPattern    = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,15}$`)
	decimalPattern = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,23})(\.[0-9]{1,24})?$`)
	cloidPattern   = regexp.MustCompile(`^0x[0-9a-f]{32}$`)
	hashPattern    = regexp.MustCompile(`^0x[0-9a-f]{64}$`)
)

type Client struct {
	base string
	http *http.Client
}

func New() *Client {
	dialer := net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}
	return newClient(origin, &http.Client{Transport: &http.Transport{
		DialContext:            dialer.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    3 * time.Second,
		ResponseHeaderTimeout:  4 * time.Second,
		MaxResponseHeaderBytes: 32 << 10,
		MaxConnsPerHost:        4,
		MaxIdleConnsPerHost:    2,
		IdleConnTimeout:        30 * time.Second,
	}})
}

// NewWithHTTP connects a TLS test fixture over loopback.
func NewWithHTTP(base string, client *http.Client) (*Client, error) {
	u, err := url.Parse(base)
	if client == nil || err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" ||
		(u.Path != "" && u.Path != "/") || !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, errors.New("Hyperliquid fixture endpoint must use HTTPS on a loopback IP")
	}
	return newClient("https://"+u.Host, client), nil
}

func newClient(base string, client *http.Client) *Client {
	copy := *client
	copy.Jar = nil
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if copy.Timeout <= 0 || copy.Timeout > 5*time.Second {
		copy.Timeout = 5 * time.Second
	}
	return &Client{base: base, http: &copy}
}

func (c *Client) info(ctx context.Context, input any, output any) (time.Time, error) {
	raw, err := json.Marshal(input)
	if err != nil {
		return time.Time{}, errors.New("encode Hyperliquid info request")
	}
	return c.post(ctx, "/info", raw, output)
}

func (c *Client) post(ctx context.Context, path string, raw []byte, output any) (time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, bytes.NewReader(raw))
	if err != nil {
		return time.Time{}, errors.New("construct Hyperliquid request")
	}
	// An exchange request must never be replayed by the HTTP transport.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return time.Time{}, ctx.Err()
		}
		return time.Time{}, fmt.Errorf("Hyperliquid %s transport failed", path)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("Hyperliquid %s returned HTTP %d", path, resp.StatusCode)
	}
	if resp.ContentLength > maxResponseBytes {
		return time.Time{}, errors.New("Hyperliquid response exceeds byte limit")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil || len(body) > maxResponseBytes {
		return time.Time{}, errors.New("read bounded Hyperliquid response")
	}
	var checked json.RawMessage
	if execution.Decode(body, &checked) != nil || json.Unmarshal(checked, output) != nil {
		return time.Time{}, fmt.Errorf("invalid Hyperliquid %s response", path)
	}
	stamp, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil || !fresh(stamp) {
		return time.Time{}, errors.New("Hyperliquid response has no fresh HTTP date")
	}
	if age := resp.Header.Get("Age"); age != "" {
		seconds, err := strconv.ParseUint(age, 10, 32)
		if err != nil || seconds > uint64(maxSnapshotAge/time.Second) {
			return time.Time{}, errors.New("stale Hyperliquid HTTP response")
		}
	}
	return stamp.UTC(), nil
}

func fresh(stamp time.Time) bool {
	now := time.Now()
	return !stamp.IsZero() && now.Sub(stamp) <= maxSnapshotAge && stamp.Sub(now) <= maxClockLead
}

func validAddress(address string) bool {
	return addressPattern.MatchString(address) && address != "0x0000000000000000000000000000000000000000"
}

func readDex(coin string) (string, bool) {
	dex, symbol, found := strings.Cut(coin, ":")
	return dex, found && dexPattern.MatchString(dex) && coinPattern.MatchString(symbol)
}

// Decimal parses Hyperliquid's exact, signed decimal strings.
func Decimal(raw string) *big.Rat {
	if !decimalPattern.MatchString(raw) {
		return nil
	}
	r, _ := new(big.Rat).SetString(raw)
	return r
}

func positive(raw string) bool    { r := Decimal(raw); return r != nil && r.Sign() > 0 }
func nonnegative(raw string) bool { r := Decimal(raw); return r != nil && r.Sign() >= 0 }
