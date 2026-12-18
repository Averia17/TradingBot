package operation_alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func Reporter(source string) func(context.Context, string, string) {
	deliver := Delivery(source)
	if deliver == nil {
		return nil
	}
	return func(ctx context.Context, code, id string) {
		deliver(context.WithoutCancel(ctx), code, id)
	}
}

// Delivery reports whether the operations outbox accepted a durable event.
func Delivery(source string) func(context.Context, string, string) bool {
	raw := os.Getenv("TRADINGBOT_ALERT_URL")
	if raw == "" {
		return nil
	}
	target, err := url.Parse(raw)
	token, tokenErr := alertToken()
	if err != nil || target.Hostname() == "" || target.User != nil || target.RawQuery != "" ||
		target.Fragment != "" || (target.Scheme != "https" && target.Scheme != "http") ||
		target.Path != "/v1/operations/alerts" || tokenErr != nil || len(token) < 32 ||
		strings.ContainsAny(token, " \t\r\n") {
		slog.Error("invalid operations outbox configuration")
		return nil
	}
	client := &http.Client{Timeout: 2500 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return func(ctx context.Context, code, id string) bool {
		body, _ := json.Marshal(map[string]string{
			"schema_version": "1", "source": source, "code": code, "reference": id,
		})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			res, err := client.Do(req)
			if err == nil {
				res.Body.Close()
				if res.StatusCode == http.StatusAccepted {
					return true
				}
			}
		}
		slog.Error("operations alert not confirmed by outbox", "code", code, "reference", id)
		return false
	}
}

func alertToken() (string, error) {
	value, path := os.Getenv("TRADINGBOT_ALERT_TOKEN"), os.Getenv("TRADINGBOT_ALERT_TOKEN_FILE")
	if path == "" {
		return value, nil
	}
	if value != "" {
		return "", errors.New("operations alert token has two sources")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 257))
	if err != nil || len(raw) > 256 {
		return "", errors.New("cannot read operations alert token")
	}
	return strings.TrimSpace(string(raw)), nil
}
