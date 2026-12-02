package tests

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_phantom"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestLocalSolanaNVDAxPhantomRoundTrip(t *testing.T) {
	runLocalSolanaNVDAxPhantomRoundTrip(t, "", "")
}

func TestLocalSolanaNVDAxPhantomRouteV2RoundTrip(t *testing.T) {
	runLocalSolanaNVDAxPhantomRoundTrip(t, jupiter_verify.NVDAxRouteV2Format, "")
}

func TestLocalSolanaNVDAxPhantomBuildRPCRoundTrip(t *testing.T) {
	runLocalSolanaNVDAxPhantomRoundTrip(t, jupiter_verify.NVDAxRouteV2Format, jupiter.SolanaRPCTransport)
}

func runLocalSolanaNVDAxPhantomRoundTrip(t *testing.T, routeInstructionFormat, transport string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	runtime := loadNVDAxLocalRuntime(t, ctx)
	dsn := fixtureJournalURL(t)
	wallet, err := solana.NewRandomPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(wallet)
	public, approval, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(approval)
	owner := wallet.PublicKey()
	chain, err := solana_balance.NewPinnedLoopback(runtime.endpoint, owner.String(), runtime.genesis)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.CloseIdleConnections)
	upstream := newNVDAxJupiterFixture(runtime, owner)
	upstream.routeInstructionFormat = routeInstructionFormat
	t.Cleanup(func() {
		if t.Failed() {
			if _, err := upstream.results(); err != nil {
				t.Logf("local Jupiter fixture: %v", err)
			}
		}
	})
	var upstreamHandler http.Handler = upstream
	build := nvdaBuildFixture{legacy: upstream, chain: chain}
	if transport == jupiter.SolanaRPCTransport {
		upstreamHandler = &build
	}
	upstreamHTTP := httptest.NewServer(upstreamHandler)
	t.Cleanup(upstreamHTTP.Close)
	api := newJupiterFixtureClient(t, upstreamHTTP)
	t.Cleanup(api.CloseIdleConnections)
	var market jupiter_phantom.Market = api
	if transport == jupiter.SolanaRPCTransport {
		market, err = jupiter.NewBuildMarket(api, chain)
		if err != nil {
			t.Fatal(err)
		}
	}
	policy, routes := nvdaLocalOwnerPolicyForTransport(t, ctx, chain, owner, routeInstructionFormat, transport)
	accounts, err := jupiter_signing.OpenPinnedPostgresReservations(ctx, dsn, owner.String(), runtime.genesis)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(accounts.Close)
	runs, err := jupiter_phantom.OpenPostgres(ctx, dsn, owner.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runs.Close)
	journal := openJournal(t, ctx, dsn)
	t.Cleanup(journal.Close)
	var executor *jupiter_execution.Service
	if transport == jupiter.SolanaRPCTransport {
		executor, err = jupiter_execution.NewRPC(journal, chain, owner.String(), policy.SHA256(), public)
	} else {
		executor, err = jupiter_execution.New(journal, api, chain, owner.String(), policy.SHA256(), public)
	}
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jupiter_signing.NewWithExternalWallet(chain, accounts, testKey(approval), policy.OwnerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	config := jupiter_phantom.Config{
		ID: jupiter_phantom.RunIDs{
			RunID: "a7fd7e49-5786-4d6c-81e4-7cb75a5f2c56", Owner: owner.String(),
			BuyIntentID: buyIntent, BuyReservationID: buyReservation, SellIntentID: sellIntent, SellReservationID: sellReservation,
		},
		BuyAmount: "1000000", Buy: routes["BUY"], Sell: routes["SELL"],
	}
	config.Buy.ExpiresAt = time.Now().UTC().Truncate(time.Microsecond).Add(90 * time.Second)
	config.Sell.ExpiresAt = config.Buy.ExpiresAt
	runner, err := jupiter_phantom.NewRunner(ctx, runs, accounts, market, chain, executor, signer, config, policy.OwnerPolicy)
	if err != nil {
		t.Fatal(err)
	}
	page := httptest.NewUnstartedServer(nil)
	handler, err := jupiter_phantom.NewHandler(runner, page.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	page.Config.Handler = handler
	page.Start()
	t.Cleanup(page.Close)
	client := page.Client()
	client.Jar, err = cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	phantomCall[struct{}](t, ctx, client, page.URL, http.MethodGet, "/", nil, http.StatusOK)
	phantomCall[struct{}](t, ctx, client, page.URL, http.MethodPost, "/api/prepare",
		map[string]string{"owner": owner.String()}, http.StatusConflict)
	if empty, err := runs.Get(ctx, config.ID.RunID); err != nil || empty.Stage != jupiter_phantom.StageStarted {
		t.Fatal("an unfunded wallet durably consumed the BUY candidate")
	}
	fundNVDAxWallet(t, ctx, runtime, owner)
	// The separate wallet boundary is simulated with an actual ephemeral
	// Ed25519 wallet. Jupiter's provider HTTP is the only substituted venue.
	prepare := func(side string) string {
		t.Helper()
		wire := phantomCall[jupiter_phantom.WalletRequest](t, ctx, client, page.URL, http.MethodPost, "/api/prepare",
			map[string]string{"owner": owner.String()}, http.StatusOK)
		if wire.Side != side || wire.FeeLamports != baseFeeLamports {
			t.Fatalf("unexpected wallet preview for %s", side)
		}
		phantomCall[struct{}](t, ctx, client, page.URL, http.MethodPost, "/api/complete",
			map[string]string{"signed_transaction_base64": wire.TransactionBase64}, http.StatusUnprocessableEntity)
		transaction, err := solana.TransactionFromBase64(wire.TransactionBase64)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := transaction.Sign(func(key solana.PublicKey) *solana.PrivateKey {
			if key == owner {
				return &wallet
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		signed, err := transaction.ToBase64()
		if err != nil {
			t.Fatal(err)
		}
		persisted, err := runs.Get(ctx, config.ID.RunID)
		if err != nil || persisted.Prepared == nil || persisted.Prepared.TransactionBase64 != wire.TransactionBase64 {
			t.Fatal("wallet was shown a different candidate from durable state")
		}
		if transport == jupiter.SolanaRPCTransport {
			if persisted.Prepared.ExecutionTransport != transport || persisted.Prepared.ProviderRequestID != "" {
				t.Fatal("direct Build candidate must not fabricate a Jupiter request ID")
			}
		} else {
			upstream.allow(upstreamExecute{
				SignedTransaction: signed, RequestID: persisted.Prepared.ProviderRequestID, LastValidHeight: persisted.Prepared.LastValidBlockHeight,
			})
		}
		return signed
	}
	complete := func(wire, pending, finalized string) jupiter_phantom.State {
		t.Helper()
		current := phantomCall[jupiter_phantom.State](t, ctx, client, page.URL, http.MethodPost, "/api/complete",
			map[string]string{"signed_transaction_base64": wire}, http.StatusOK)
		if current.Phase != pending {
			t.Fatalf("wallet submission did not enter %s", pending)
		}
		reconcileCtx, cancel := context.WithTimeout(ctx, 32*time.Second)
		defer cancel()
		tick := time.NewTicker(150 * time.Millisecond)
		defer tick.Stop()
		for current.Phase != finalized {
			select {
			case <-reconcileCtx.Done():
				t.Fatal("manual swap never reconciled")
			case <-tick.C:
			}
			current = phantomCall[jupiter_phantom.State](t, reconcileCtx, client, page.URL, http.MethodPost, "/api/reconcile",
				struct{}{}, http.StatusOK)
		}
		return current
	}
	if got := complete(prepare("BUY"), "buy_pending", "sell_ready"); got.Buy == nil || got.Buy.InputAmount != config.BuyAmount {
		t.Fatal("SELL opened without exact BUY settlement")
	}
	finished := complete(prepare("SELL"), "sell_pending", "complete")
	if finished.Buy == nil || finished.Sell == nil || finished.Sell.InputAmount != finished.Buy.OutputAmount {
		t.Fatal("SELL did not use only finalized BUY output")
	}
	wantProviderSends := 2
	if transport == jupiter.SolanaRPCTransport {
		wantProviderSends = 0
		if build.calls.Load() != 2 {
			t.Fatalf("expected one upstream Build call per manual leg, got %d", build.calls.Load())
		}
		for _, intent := range []string{buyIntent, sellIntent} {
			receipt, err := executor.Receipt(ctx, intent)
			if err != nil || receipt.SchemaVersion != "2" || receipt.ExecutionTransport != transport ||
				receipt.ProviderRequestID != "" || receipt.ProviderStatus != "accepted" ||
				receipt.ChainStatus == nil || receipt.ChainStatus.State != "finalized_success" {
				t.Fatalf("invalid finalized RPC receipt: %+v, %v", receipt, err)
			}
		}
	}
	if sends, err := upstream.results(); sends != wantProviderSends || err != nil {
		t.Fatalf("expected %d Jupiter submissions, got %d: %v", wantProviderSends, sends, err)
	}
	t.Logf("manual BUY slot %d: %s USDC -> %s NVDAx raw", finished.Buy.TransactionSlot, finished.Buy.InputAmount, finished.Buy.OutputAmount)
	t.Logf("manual SELL slot %d: %s raw USDC, total %d local lamports", finished.Sell.TransactionSlot, finished.Sell.OutputAmount,
		proofAmount(t, finished.Buy.FeeLamports)+proofAmount(t, finished.Sell.FeeLamports))
}

func phantomCall[T any](t *testing.T, ctx context.Context, client *http.Client, origin, method, path string, body any, status int) T {
	t.Helper()
	var result T
	wire, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequestWithContext(ctx, method, origin+path, bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Origin", origin)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != status {
		var details map[string]string
		_ = json.NewDecoder(response.Body).Decode(&details)
		t.Fatalf("%s returned %d (want %d): %s", path, response.StatusCode, status, details["error"])
	}
	if status == http.StatusOK && path != "/" {
		if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
			t.Fatal(err)
		}
	}
	return result
}
