package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/trading-api/internal/jobs_http"
)

func TestOrdersWaitsForPolicyToBeReadableAgain(t *testing.T) {
	policy, err := os.ReadFile("../../../../contracts/valid-paper-policy.json")
	if err != nil {
		t.Fatal(err)
	}
	policyPath := filepath.Join(t.TempDir(), "policy.json")
	firstPass := make(chan error, 1)
	resumed := make(chan struct{}, 1)
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != jobs_http.PathPrefix+"ready" {
			t.Errorf("unexpected dispatch request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch requests.Add(1) {
		case 1:
			firstPass <- os.Remove(policyPath)
		case 2:
			if _, err := os.Stat(policyPath); err != nil {
				t.Errorf("dispatch continued with an unavailable owner policy: %v", err)
			}
			resumed <- struct{}{}
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, "[]")
	}))
	defer server.Close()
	t.Setenv("TRADINGBOT_TRADING_API_URL", server.URL)
	t.Setenv("TRADINGBOT_ACCOUNTS_URL", server.URL)
	t.Setenv("TRADINGBOT_PAPER_INTERNAL_TOKEN_FILE", "")
	t.Setenv("TRADINGBOT_PAPER_INTERNAL_TOKEN", strings.Repeat("a", 32))
	args := []string{"orders", "--account", "11111111-1111-4111-8111-111111111111", "--policy", policyPath}
	polled := append(args, "--poll-interval", "1s")
	for _, command := range [][]string{args, polled} {
		if err := run(t.Context(), "", command, io.Discard, time.Now); !errors.Is(err, os.ErrNotExist) || requests.Load() != 0 {
			t.Fatalf("orders started dispatch with a missing initial policy: %v", err)
		}
	}
	if err := os.WriteFile(policyPath, policy, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- run(ctx, "", polled, io.Discard, time.Now) }()
	select {
	case err := <-firstPass:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-finished:
		t.Fatalf("orders exited before the first dispatch pass: %v", err)
	case <-ctx.Done():
		t.Fatal("orders did not reach the first dispatch pass")
	}
	select {
	case err := <-finished:
		t.Fatalf("orders exited during a temporary policy read failure: %v", err)
	case <-time.After(1500 * time.Millisecond):
	}
	if err := os.WriteFile(policyPath, policy, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-resumed:
		cancel()
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	case err := <-finished:
		t.Fatalf("orders exited before policy recovery: %v", err)
	case <-ctx.Done():
		t.Fatal("orders did not resume after the owner policy was restored")
	}
}
