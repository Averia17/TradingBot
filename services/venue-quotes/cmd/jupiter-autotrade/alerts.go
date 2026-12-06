package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tradingbot/venue-quotes/internal/secret_file"
)

type alertReporter func(context.Context, string, string)

func loadAlertReporter(getenv func(string) string) (alertReporter, error) {
	raw := getenv("TRADINGBOT_ALERT_URL")
	if raw == "" {
		return func(context.Context, string, string) {}, nil
	}
	target, err := url.Parse(raw)
	if err != nil || target.Hostname() == "" || target.User != nil || target.RawQuery != "" ||
		target.Fragment != "" || (target.Scheme != "https" && target.Scheme != "http") ||
		target.Path != "/v1/operations/alerts" {
		return nil, errors.New("invalid operations alert URL")
	}
	token, err := secret_file.Value(getenv, "TRADINGBOT_ALERT_TOKEN")
	if err != nil || len(token) < 32 || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("invalid operations alert token")
	}
	client := &http.Client{Timeout: 2500 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	return func(ctx context.Context, code, reference string) {
		body, _ := json.Marshal(map[string]string{
			"schema_version": "1", "source": "jupiter-autotrade", "code": code, "reference": reference,
		})
		req, err := http.NewRequestWithContext(context.WithoutCancel(ctx), http.MethodPost, target.String(), bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			res, err := client.Do(req)
			if err == nil {
				res.Body.Close()
				if res.StatusCode == http.StatusAccepted {
					return
				}
			}
		}
		slog.Error("operations alert not confirmed by outbox", "code", code, "reference", reference)
	}, nil
}
