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
type operationReporter func(context.Context, string, string, string) error

func loadAlertReporter(getenv func(string) string) (alertReporter, error) {
	publish, err := loadOperationReporter(getenv)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, code, reference string) {
		if err := publish(context.WithoutCancel(ctx), code, reference, ""); err != nil {
			slog.Error("operations alert not confirmed by outbox", "code", code, "reference", reference)
		}
	}, nil
}

func loadOperationReporter(getenv func(string) string) (operationReporter, error) {
	raw := getenv("TRADINGBOT_ALERT_URL")
	if raw == "" {
		return func(context.Context, string, string, string) error { return nil }, nil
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
	return func(ctx context.Context, code, reference, detail string) error {
		event := map[string]string{
			"schema_version": "1", "source": "jupiter-autotrade", "code": code, "reference": reference,
		}
		if detail != "" {
			event["detail"] = detail
		}
		body, _ := json.Marshal(event)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(body))
		if err == nil {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("Content-Type", "application/json")
			res, err := client.Do(req)
			if err == nil {
				res.Body.Close()
				if res.StatusCode == http.StatusAccepted {
					return nil
				}
			}
		}
		return errors.New("operations alert not confirmed by outbox")
	}, nil
}
