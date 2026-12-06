package main

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

func alertReporter() func(context.Context, string, string) {
	raw := os.Getenv("TRADINGBOT_ALERT_URL")
	if raw == "" {
		return nil
	}
	target, err := url.Parse(raw)
	token := os.Getenv("TRADINGBOT_ALERT_TOKEN")
	var tokenErr error
	if token == "" && os.Getenv("TRADINGBOT_ALERT_TOKEN_FILE") != "" {
		var data []byte
		data, tokenErr = readFile("TRADINGBOT_ALERT_TOKEN_FILE", 256)
		token = string(data)
	} else if token != "" && os.Getenv("TRADINGBOT_ALERT_TOKEN_FILE") != "" {
		token = ""
	}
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
	return func(ctx context.Context, code, id string) {
		body, _ := json.Marshal(map[string]string{
			"schema_version": "1", "source": "short-execution", "code": code, "reference": id,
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
		slog.Error("operations alert not confirmed by outbox", "code", code, "reference", id)
	}
}
