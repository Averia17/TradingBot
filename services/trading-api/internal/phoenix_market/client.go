// Package phoenix_market reads public Phoenix perpetual market data.
package phoenix_market

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"tradingbot/trading-api/internal/contract"
)

const (
	publicOrigin = "https://perp-api.phoenix.trade"
	bodyLimit    = 384 << 10
	maxHTTPAge   = 15 * time.Second
)

var symbolPattern = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,15}$`)

type Client struct {
	base string
	http *http.Client
}

type Source struct {
	Path       string    `json:"path"`
	SHA256     string    `json:"sha256"`
	ServerTime time.Time `json:"server_time"`
	ReceivedAt time.Time `json:"received_at"`
}

func New() *Client {
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	return newClient(&http.Client{Transport: &http.Transport{
		DialContext:            dialer.DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    3 * time.Second,
		ResponseHeaderTimeout:  4 * time.Second,
		MaxResponseHeaderBytes: 16 << 10,
		MaxConnsPerHost:        5,
		MaxIdleConnsPerHost:    2,
		IdleConnTimeout:        30 * time.Second,
	}}, publicOrigin)
}

// NewWithHTTP wires a TLS test server without exposing an external host override.
func NewWithHTTP(httpClient *http.Client, testBaseURL string) (*Client, error) {
	testURL, err := url.Parse(testBaseURL)
	if httpClient == nil || err != nil || testURL.Scheme != "https" || testURL.User != nil ||
		testURL.Opaque != "" || testURL.RawQuery != "" || testURL.ForceQuery || testURL.Fragment != "" ||
		testURL.RawPath != "" || (testURL.Path != "" && testURL.Path != "/") ||
		!net.ParseIP(testURL.Hostname()).IsLoopback() {
		return nil, errors.New("Phoenix fixture endpoint must use HTTPS on a loopback IP")
	}
	return newClient(httpClient, "https://"+testURL.Host), nil
}

func newClient(httpClient *http.Client, base string) *Client {
	copy := *httpClient
	copy.Jar = nil
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if copy.Timeout <= 0 || copy.Timeout > 5*time.Second {
		copy.Timeout = 5 * time.Second
	}
	return &Client{base: base, http: &copy}
}

func (c *Client) get(ctx context.Context, path string, out any) (Source, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return Source{}, fmt.Errorf("construct Phoenix GET %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := c.http.Do(req)
	if err != nil {
		return Source{}, fmt.Errorf("fetch Phoenix %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Source{}, fmt.Errorf("Phoenix %s returned HTTP %d", path, resp.StatusCode)
	}
	if resp.ContentLength > bodyLimit {
		return Source{}, fmt.Errorf("Phoenix %s response exceeds the byte limit", path)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, bodyLimit+1))
	if err != nil || len(raw) > bodyLimit {
		return Source{}, fmt.Errorf("read bounded Phoenix %s response", path)
	}
	received := time.Now().UTC()
	serverTime, err := http.ParseTime(resp.Header.Get("Date"))
	if err != nil || !fresh(serverTime, received, maxHTTPAge) {
		return Source{}, fmt.Errorf("Phoenix %s response has no fresh HTTP date", path)
	}
	if value := resp.Header.Get("Age"); value != "" {
		age, err := strconv.ParseUint(value, 10, 32)
		if err != nil || age > uint64(maxHTTPAge/time.Second) {
			return Source{}, fmt.Errorf("Phoenix %s response is cached past its age limit", path)
		}
	}
	var checked json.RawMessage
	// Provider schemas may grow. Reject duplicate fields before decoding the
	// exact values used by the research policy.
	if contract.Decode(raw, nil, &checked) != nil || json.Unmarshal(checked, out) != nil {
		return Source{}, fmt.Errorf("invalid Phoenix %s response", path)
	}
	return Source{Path: path, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw)),
		ServerTime: serverTime.UTC(), ReceivedAt: received}, nil
}

func fresh(stamp, now time.Time, maximum time.Duration) bool {
	return !stamp.IsZero() && !stamp.After(now) && now.Sub(stamp) <= maximum
}
