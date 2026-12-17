package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
)

const followUpCaptureURLEnv = "TRADINGBOT_JUPITER_FOLLOW_UP_CAPTURE_URL"

type followUpCapture struct {
	endpoint string
	token    string
	client   *http.Client
}

func (c *followUpCapture) checkAccess(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	origin, err := url.Parse(c.endpoint)
	if err != nil {
		return errors.New("invalid follow-up evidence capture origin")
	}
	origin.Path = "/readyz"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin.String(), nil)
	if err != nil {
		return errors.New("invalid follow-up evidence capture origin")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	response, err := c.client.Do(req)
	if err != nil {
		return errors.New("follow-up evidence capture unavailable")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		return errors.New("market publisher rejected the follow-up token")
	}
	if response.StatusCode != http.StatusNoContent {
		return errors.New("follow-up evidence capture unavailable")
	}
	return nil
}

func newFollowUpCapture(origin, token string) (*followUpCapture, error) {
	if origin == "" {
		return nil, nil
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || token == "" {
		return nil, errors.New("invalid follow-up evidence capture origin or credential")
	}
	u.Path = "/v1/follow-up-evidence"
	return &followUpCapture{u.String(), token, &http.Client{Timeout: 28 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (c *followUpCapture) refresh(ctx context.Context, task jupiter_autotrade.FollowUpTask,
	base jupiter_autotrade.ResearchReference,
) (*jupiter_autotrade.ResearchReference, error) {
	if c == nil {
		return nil, nil
	}
	if task.Plan.TriggerSource() == jupiter_autotrade.IntradayBreakout {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 12*time.Second)
		defer cancel()
	}
	raw, err := json.Marshal(struct {
		Version    string    `json:"schema_version"`
		Source     string    `json:"source"`
		Symbol     string    `json:"symbol"`
		SecurityID string    `json:"security_id"`
		After      time.Time `json:"after"`
		BaseSHA256 string    `json:"base_archive_sha256"`
	}{"1.0", task.Plan.TriggerSource(), task.Symbol, task.SecurityID, task.Parent.AsOf, base.SHA256})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	response, err := c.client.Do(req)
	if err != nil {
		return nil, errors.New("follow-up evidence capture did not respond")
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("follow-up evidence capture failed")
	}
	var pin jupiter_autotrade.ResearchReference
	limited := &io.LimitedReader{R: response.Body, N: 2048}
	decoder := json.NewDecoder(limited)
	decoder.DisallowUnknownFields()
	if decoder.Decode(&pin) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || limited.N == 0 {
		return nil, errors.New("invalid follow-up evidence archive reference")
	}
	return &pin, nil
}
