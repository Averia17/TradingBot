package tests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"testing"

	"tradingbot/venue-quotes/internal/jupiter_phantom"
)

type reviewRun struct{}

func (reviewRun) State(context.Context) (jupiter_phantom.State, error) {
	return jupiter_phantom.State{Owner: usdcMint, Phase: "buy_ready", Asset: "TSLAx"}, nil
}

func (reviewRun) Prepare(context.Context, string) (jupiter_phantom.WalletRequest, error) {
	return jupiter_phantom.WalletRequest{}, jupiter_phantom.ErrStage
}

func (reviewRun) Complete(context.Context, string) (jupiter_phantom.State, error) {
	return jupiter_phantom.State{}, jupiter_phantom.ErrStage
}

func (reviewRun) Reconcile(context.Context) (jupiter_phantom.State, error) {
	return jupiter_phantom.State{}, jupiter_phantom.ErrStage
}

func TestPhantomPrivateReviewAuthenticatesBeforeStartingSession(t *testing.T) {
	const origin = "https://review.example.net"
	const secret = "review-test-password"
	digest := sha256.Sum256([]byte(secret))
	handler, err := jupiter_phantom.NewPrivateReviewHandler(reviewRun{}, "127.0.0.1:8181", origin, hex.EncodeToString(digest[:]))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	call := func(host, password string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, server.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		if password != "" {
			req.SetBasicAuth("tradingbot", password)
		}
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		return resp
	}
	for _, host := range []string{"127.0.0.1:8181", "other.example.net"} {
		if resp := call(host, secret); resp.StatusCode != http.StatusBadRequest || len(resp.Cookies()) != 0 {
			t.Fatalf("unexpected host %s accepted: %d", host, resp.StatusCode)
		}
	}
	if resp := call("review.example.net", "wrong"); resp.StatusCode != http.StatusUnauthorized || len(resp.Cookies()) != 0 {
		t.Fatalf("bad credentials accepted: %d", resp.StatusCode)
	}
	resp := call("review.example.net", secret)
	cookies := resp.Cookies()
	if resp.StatusCode != http.StatusOK || len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
		t.Fatalf("secure authenticated session unavailable: %d", resp.StatusCode)
	}
}
