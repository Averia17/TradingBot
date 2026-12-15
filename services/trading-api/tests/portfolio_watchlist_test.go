package tests

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"tradingbot/trading-api/internal/trading_api"
)

func TestPortfolioWatchlist(t *testing.T) {
	const path = "/v1/research/portfolio-watchlist"
	start := portfolioRefreshFixture(t, false)
	api := start(nil)
	unauthenticated := api
	unauthenticated.token = ""
	unauthenticated.request(t, http.MethodGet, path, nil, 401)
	unauthenticated.request(t, http.MethodGet, path+"/collection", nil, 401)

	type watchlist struct {
		Status     string `json:"status"`
		Securities []struct {
			Symbol string `json:"symbol"`
		} `json:"securities"`
	}
	expect := func(reply response, want ...string) {
		t.Helper()
		var got []string
		for _, security := range decode[watchlist](t, reply.body).Securities {
			got = append(got, security.Symbol)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("watchlist = %v, want %v", got, want)
		}
	}
	expectStatus := func(reply response, want string) {
		t.Helper()
		if got := decode[watchlist](t, reply.body).Status; got != want {
			t.Fatalf("watchlist status = %q, want %q", got, want)
		}
	}
	change := func(id int, action, symbol string) object {
		return object{"schema_version": "1.0", "request_id": testID(id), "action": action, "symbol": symbol}
	}
	ready := api.request(t, http.MethodGet, path, nil, 200)
	expect(ready, "NVDA")
	expectStatus(ready, "ready")
	available := api.request(t, http.MethodGet, path+"/available?prefix=A", nil, 200)
	expect(available, "AAPL")
	expectStatus(available, "available")
	expect(api.request(t, http.MethodGet, path+"/available", nil, 200), "AAPL", "TSLA")
	api.request(t, http.MethodPost, path, change(91, "add", "MSFT"), 422)
	api.request(t, http.MethodPost, path, change(92, "add", "FAKE"), 422)
	api.request(t, http.MethodPost, path, change(93, "add", "bad ticker"), 400)
	api.request(t, http.MethodPost, path, change(93, "add", "AMD"), 422)
	unauthenticated.request(t, http.MethodPost, path, change(93, "remove", "NVDA"), 401)
	added := api.request(t, http.MethodPost, path, fixture(t, "valid-portfolio-watchlist-change"), 200)
	expect(added, "AAPL", "NVDA")
	expectStatus(added, "added")
	expectStatus(api.request(t, http.MethodPost, path, change(101, "add", "AAPL"), 200), "unchanged")
	collection := api.request(t, http.MethodGet, path+"/collection", nil, 200)
	expect(collection, "AAPL", "NVDA")
	scope := decode[struct {
		InputRef string `json:"input_ref"`
		Revision int64  `json:"watchlist_revision"`
	}](t, collection.body)
	if scope.InputRef != "current.json" || scope.Revision != 1 {
		t.Fatalf("unexpected collection scope: %s", collection.body)
	}
	removed := api.request(t, http.MethodPost, path, change(95, "remove", "NVDA"), 200)
	expect(removed, "AAPL")
	expectStatus(removed, "removed")
	expect(api.request(t, http.MethodPost, path, change(96, "remove", "AAPL"), 200))
	replayed := api.request(t, http.MethodPost, path, change(94, "add", "AAPL"), 200)
	expect(replayed)
	expectStatus(replayed, "replayed")
	api.request(t, http.MethodPost, path, change(94, "add", "TSLA"), 409)

	restarted := start(nil)
	expect(restarted.request(t, http.MethodGet, path, nil, 200))
	expect(restarted.request(t, http.MethodGet, path+"/collection", nil, 200))
	expect(restarted.request(t, http.MethodPost, path, change(97, "add", "AAPL"), 200), "AAPL")
	refresh := restarted.request(t, http.MethodPost, trading_api.PortfolioRefreshPath, object{"request_id": testID(98)}, 202)
	job := decode[struct {
		ID string `json:"job_id"`
	}](t, refresh.body)
	scheduler := restarted
	scheduler.token = strings.Repeat("b", 64)
	durable := scheduler.request(t, http.MethodGet, jobsPath+"/"+job.ID, nil, 200)
	if !strings.Contains(string(durable.body), `"requested_symbols":["AAPL"]`) {
		t.Fatalf("new job did not use the updated watchlist: %s", durable.body)
	}
	expect(restarted.request(t, http.MethodPost, path, change(99, "add", "TSLA"), 200), "AAPL", "TSLA")
	reply := restarted.request(t, http.MethodPost, trading_api.PortfolioRefreshPath, object{"request_id": testID(100)}, 409)
	requireError(t, reply, "watchlist_refresh_pending")
}

func TestPortfolioWatchlistHeldPosition(t *testing.T) {
	api := portfolioRefreshFixture(t, true)(nil)
	reply := api.request(t, http.MethodPost, trading_api.PortfolioWatchlistPath,
		object{"schema_version": "1.0", "request_id": testID(120), "action": "remove", "symbol": "NVDA"}, 200)
	if !strings.Contains(string(reply.body), `"securities":[]`) {
		t.Fatal("NVDA was not removed from the watchlist")
	}
	scope := api.request(t, http.MethodGet, trading_api.PortfolioWatchlistPath+"/collection", nil, 200)
	if !strings.Contains(string(scope.body), `"securities":[{"symbol":"NVDA","security_id":"nvidia"}]`) {
		t.Fatalf("market collection did not retain the held security: %s", scope.body)
	}
	refresh := api.request(t, http.MethodPost, trading_api.PortfolioRefreshPath, object{"request_id": testID(121)}, 202)
	job := decode[struct {
		ID string `json:"job_id"`
	}](t, refresh.body)
	api.token = strings.Repeat("b", 64)
	durable := api.request(t, http.MethodGet, jobsPath+"/"+job.ID, nil, 200)
	if !strings.Contains(string(durable.body), `"requested_symbols":["NVDA"]`) {
		t.Fatalf("new job did not include the held security: %s", durable.body)
	}
}

func TestPortfolioWatchlistConcurrent(t *testing.T) {
	api := startPortfolioRefresh(t)
	const path = "/v1/research/portfolio-watchlist"
	results := make(chan error, 2)
	for id, symbol := range []string{"AAPL", "TSLA"} {
		raw := encode(t, object{"schema_version": "1.0", "request_id": testID(110 + id), "action": "add", "symbol": symbol})
		go func() {
			reply, err := api.do(t.Context(), http.MethodPost, path, "application/json", raw)
			if err == nil && reply.status != 200 {
				err = fmt.Errorf("HTTP %d: %s", reply.status, reply.body)
			}
			results <- err
		}()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	reply := api.request(t, http.MethodGet, path, nil, 200)
	var symbols []string
	for _, entry := range decode[struct{ Securities []struct{ Symbol string } }](t, reply.body).Securities {
		symbols = append(symbols, entry.Symbol)
	}
	if !slices.Equal(symbols, []string{"AAPL", "NVDA", "TSLA"}) {
		t.Fatalf("concurrent changes lost an update: %v", symbols)
	}
}
