// Package phoenix builds and observes transactions through Phoenix's official API.
package phoenix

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

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/phoenix_verify"
)

const (
	origin         = "https://perp-api.phoenix.trade"
	bodyLimit      = 512 << 10
	maxSnapshotAge = 15 * time.Second
)

var (
	symbolPattern = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,15}$`)
	wireDecimal   = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]{1,2})?$`)
)

type Client struct {
	authority       string
	pdaIndex        uint8
	subaccountIndex uint8
	traderPDA       string
	base            string
	http            *http.Client
}

func New(authority string, pdaIndex, subaccountIndex uint8, traderPDA string) (*Client, error) {
	dialer := net.Dialer{Timeout: 3 * time.Second}
	client := &http.Client{Transport: &http.Transport{
		DialContext:            dialer.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    3 * time.Second,
		ResponseHeaderTimeout:  4 * time.Second,
		MaxResponseHeaderBytes: 16 << 10,
		MaxConnsPerHost:        2,
		MaxIdleConnsPerHost:    1,
		IdleConnTimeout:        30 * time.Second,
	}}
	return newClient(authority, pdaIndex, subaccountIndex, traderPDA, origin, client)
}

// NewWithHTTP connects an HTTPS loopback fixture to the same adapter.
func NewWithHTTP(authority string, pdaIndex, subaccountIndex uint8, traderPDA, base string, client *http.Client) (*Client, error) {
	u, err := url.Parse(base)
	if client == nil || err != nil || u.Scheme != "https" || u.User != nil || u.Opaque != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" ||
		(u.Path != "" && u.Path != "/") || !net.ParseIP(u.Hostname()).IsLoopback() {
		return nil, errors.New("Phoenix fixture endpoint must use HTTPS on a loopback IP")
	}
	return newClient(authority, pdaIndex, subaccountIndex, traderPDA, "https://"+u.Host, client)
}

func newClient(authority string, pdaIndex, subaccountIndex uint8, traderPDA, base string, client *http.Client) (*Client, error) {
	if _, err := publicKey(authority); err != nil || subaccountIndex == 0 {
		return nil, errors.New("Phoenix requires a valid authority and isolated subaccount index")
	}
	if _, err := publicKey(traderPDA); err != nil {
		return nil, errors.New("invalid Phoenix isolated trader PDA")
	}
	derived, err := phoenix_verify.DeriveTraderAccount(authority, pdaIndex, subaccountIndex)
	if err != nil || derived != traderPDA {
		return nil, errors.New("Phoenix trader PDA does not match the configured authority and indexes")
	}
	transport := *client
	transport.Jar = nil
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if transport.Timeout <= 0 || transport.Timeout > 5*time.Second {
		transport.Timeout = 5 * time.Second
	}
	return &Client{
		authority: authority, pdaIndex: pdaIndex, subaccountIndex: subaccountIndex,
		traderPDA: traderPDA, base: base, http: &transport,
	}, nil
}

func (c *Client) request(ctx context.Context, method, path string, query url.Values, input, out any) (time.Time, error) {
	target := c.base + path
	if len(query) != 0 {
		target += "?" + query.Encode()
	}
	var body io.Reader
	if input != nil {
		raw, err := json.Marshal(input)
		if err != nil {
			return time.Time{}, errors.New("encode Phoenix request")
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return time.Time{}, errors.New("construct Phoenix request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return time.Time{}, ctx.Err()
		}
		return time.Time{}, fmt.Errorf("Phoenix %s %s transport failed", method, path)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("Phoenix %s %s returned HTTP %d", method, path, resp.StatusCode)
	}
	if resp.ContentLength > bodyLimit {
		return time.Time{}, errors.New("Phoenix response exceeds the byte limit")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil || len(raw) > bodyLimit {
		return time.Time{}, errors.New("read bounded Phoenix response")
	}
	stamp, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil || !fresh(stamp, time.Now()) {
		return time.Time{}, errors.New("Phoenix response lacks a fresh HTTP date")
	}
	if age := resp.Header.Get("Age"); age != "" {
		value, err := strconv.ParseUint(age, 10, 32)
		if err != nil || value > uint64(maxSnapshotAge/time.Second) {
			return time.Time{}, errors.New("Phoenix response cache is stale")
		}
	}
	var checked json.RawMessage
	if execution.Decode(raw, &checked) != nil || json.Unmarshal(checked, out) != nil {
		return time.Time{}, fmt.Errorf("invalid Phoenix %s %s response", method, path)
	}
	return stamp.UTC(), nil
}

func fresh(stamp, now time.Time) bool {
	return !stamp.IsZero() && !stamp.After(now) && now.Sub(stamp) <= maxSnapshotAge
}

func publicKey(raw string) (solana.PublicKey, error) {
	if len(raw) < 32 || len(raw) > 44 {
		return solana.PublicKey{}, errors.New("invalid Solana public key")
	}
	key, err := solana.PublicKeyFromBase58(raw)
	if err != nil || key == (solana.PublicKey{}) || key.String() != raw {
		return solana.PublicKey{}, errors.New("invalid Solana public key")
	}
	return key, nil
}

func decimal(raw string) *big.Rat {
	if len(raw) > 48 || !wireDecimal.MatchString(raw) {
		return nil
	}
	n, _ := new(big.Rat).SetString(raw)
	return n
}

type exactDecimal struct{ Value *big.Rat }

func (d *exactDecimal) UnmarshalJSON(raw []byte) error {
	if string(raw) == "null" {
		d.Value = nil
		return nil
	}
	text := string(raw)
	if len(raw) != 0 && raw[0] == '"' && json.Unmarshal(raw, &text) != nil {
		return errors.New("invalid Phoenix decimal")
	}
	d.Value = decimal(text)
	if d.Value == nil {
		return errors.New("invalid Phoenix decimal")
	}
	return nil
}

func units(value, step *big.Rat) (uint64, bool) {
	if value == nil || step == nil || value.Sign() <= 0 || step.Sign() <= 0 {
		return 0, false
	}
	quotient := new(big.Rat).Quo(value, step)
	return quotient.Num().Uint64(), quotient.IsInt() && quotient.Num().IsUint64()
}

func fixed(value *big.Rat, places int) string {
	return strings.TrimRight(strings.TrimRight(value.FloatString(places), "0"), ".")
}
