package tests

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestAutotradeManualControl(t *testing.T) {
	ctx := t.Context()
	dsn := fixtureJournalURL(t)
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	store, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	owner := solana.NewWallet().PublicKey().String()
	control, err := store.OpenControl(ctx, owner, jupiter_autotrade.TradeMode{Manual: true, Live: true})
	if err != nil {
		t.Fatal(err)
	}
	mode, err := control.Mode(ctx)
	if err != nil || mode.Automatic() || !mode.Manual {
		t.Fatalf("manual priority: %+v %v", mode, err)
	}
	trade, quote := controlQuote(owner)
	if err := control.Stage(ctx, mode, trade, quote); err != nil {
		t.Fatal(err)
	}
	waiting, err := control.Waiting(ctx)
	if err != nil || waiting == nil || waiting.ID != trade.IntentID || waiting.OutAmount != quote.OutAmount {
		t.Fatalf("waiting for the exact quote: %+v %v", waiting, err)
	}
	approved, err := control.Approved(ctx)
	if err != nil || approved != nil {
		t.Fatalf("quote available to dispatch before owner approval: %+v %v", approved, err)
	}
	if err := control.Decide(ctx, trade.IntentID, true); err != nil {
		t.Fatal(err)
	}
	approved, err = control.Approved(ctx)
	if err != nil || approved == nil {
		t.Fatalf("owner approval missing: %+v %v", approved, err)
	}
	calls := 0
	for range 2 {
		err = control.Dispatch(ctx, approved.ID, func(_ context.Context, saved jupiter_autotrade.Review) (string, error) {
			calls++
			if saved.Limit.Asset != quote.AssetMint || saved.Limit.MinOut != quote.MinOutAmount ||
				saved.Trade.RawAmount != trade.RawAmount || !saved.Trade.ExpiresAt.After(trade.ExpiresAt) {
				t.Fatal("dispatch did not bind the new attempt to the acknowledged price limit")
			}
			if _, err := control.Set(ctx, "manual", false); !errors.Is(err, jupiter_autotrade.ErrStoreConflict) {
				t.Fatalf("changed modes during dispatch: %v", err)
			}
			return jupiter_autotrade.OutcomeSettled, nil
		})
		if err != nil && !errors.Is(err, jupiter_autotrade.ErrReviewUnavailable) {
			t.Fatal(err)
		}
	}
	if calls != 1 {
		t.Fatalf("approved dispatch ran %d times", calls)
	}
	if _, err := control.Set(ctx, "manual", false); err != nil {
		t.Fatal(err)
	}
	if _, err := store.OpenControl(ctx, owner, jupiter_autotrade.TradeMode{Manual: true}); err != nil {
		t.Fatal(err)
	}
	mode, err = control.Mode(ctx)
	if err != nil || !mode.Automatic() {
		t.Fatalf("persisted live mode: %+v %v", mode, err)
	}
}

func TestTradingControlHTTP(t *testing.T) {
	ctx := t.Context()
	dsn := fixtureJournalURL(t)
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	store, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	owner := solana.NewWallet().PublicKey().String()
	control, err := store.OpenControl(ctx, owner, jupiter_autotrade.TradeMode{})
	if err != nil {
		t.Fatal(err)
	}
	token := strings.Repeat("c", 64)
	handler, err := jupiter_autotrade.NewControlHandler(control, token)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	request := func(method, path, body string, authenticated bool, want int, output any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, server.URL+jupiter_autotrade.ControlPath+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if authenticated {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("%s %s: got status %d, want %d", method, path, response.StatusCode, want)
		}
		if output != nil {
			decoder := json.NewDecoder(response.Body)
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(output); err != nil {
				t.Fatal(err)
			}
		}
	}
	request("PUT", "mode/live", `{"enabled":true}`, false, 401, nil)
	request("PUT", "mode/manual", `{}`, true, 400, nil)
	const buy = `{"request_id":"9de6c892-015e-409b-abc5-7ceface87ba0","symbol":"NVDA","raw_amount":"10000000"}`
	request("POST", "buy-requests", buy, false, 401, nil)
	request("POST", "buy-requests", buy, true, 409, nil)
	var mode jupiter_autotrade.TradeMode
	request("PUT", "mode/manual", `{"enabled":true}`, true, 200, &mode)
	if !mode.Manual || mode.Live {
		t.Fatalf("manual alone must be active: %+v", mode)
	}
	request("POST", "buy-requests", strings.Replace(buy, "10000000", "100.00", 1), true, 400, nil)
	request("POST", "buy-requests", buy, true, 204, nil)
	request("POST", "buy-requests", buy, true, 204, nil)
	request("POST", "buy-requests", strings.Replace(buy, "10000000", "10000001", 1), true, 409, nil)
	manual, err := control.NextManualBuy(ctx)
	if err != nil || manual == nil || manual.Symbol != "NVDA" || manual.RawAmount != "10000000" || manual.Revision != mode.Revision {
		t.Fatalf("missing the exact durable purchase request: %+v %v", manual, err)
	}
	if next, err := control.NextManualBuy(ctx); err != nil || next != nil {
		t.Fatalf("request leased twice: %+v %v", next, err)
	}
	if err := control.FinishManualBuy(ctx, *manual, jupiter_autotrade.ManualBuyRouteUnavailable); err != nil {
		t.Fatal(err)
	}
	trade, quote := controlQuote(owner)
	worse := quote
	worse.MinOutAmount = "1"
	if err := control.Stage(ctx, mode, trade, worse); !errors.Is(err, jupiter_autotrade.ErrStoreInvalid) {
		t.Fatalf("accepted worse-than-quoted price: %v", err)
	}
	if err := control.Stage(ctx, mode, trade, quote); err != nil {
		t.Fatal(err)
	}
	var result struct {
		Review *jupiter_autotrade.ReviewNotice `json:"review"`
		Result *jupiter_autotrade.ReviewResult `json:"result"`
	}
	request("GET", "reviews", "", true, 200, &result)
	if result.Review == nil || result.Review.Symbol != "NVDAx" || result.Review.FeeLamports != "5020" {
		t.Fatalf("missing immutable quote terms: %+v", result.Review)
	}
	path := "reviews/" + trade.IntentID
	request("POST", path, `{"approve":true}`, false, 401, nil)
	request("PUT", "mode/manual", `{"enabled":true}`, true, 200, &mode)
	request("POST", path, `{"approve":true}`, true, 204, nil)
	request("PUT", "mode/manual", `{"enabled":false}`, true, 200, &mode)
	request("POST", path, `{"approve":true}`, true, 409, nil)
	if err := control.Dispatch(ctx, trade.IntentID, func(context.Context, jupiter_autotrade.Review) (string, error) {
		t.Error("dispatched stale approval after disabling manual mode")
		return "", nil
	}); !errors.Is(err, jupiter_autotrade.ErrReviewUnavailable) {
		t.Fatal(err)
	}
	request("PUT", "mode/manual", `{"enabled":true}`, true, 200, &mode)
	trade.IntentID = "62251901-c771-4317-bc46-8fa72bdd36d4"
	trade.Side, trade.RawAmount = "SELL", quote.OutAmount
	quote.Side, quote.InAmount, quote.OutAmount, quote.MinOutAmount = trade.Side, trade.RawAmount, "10000000", "10000000"
	quote.InputMint, quote.OutputMint = quote.OutputMint, quote.InputMint
	worse = quote
	worse.MinOutAmount = "9999999"
	if err := control.Stage(ctx, mode, trade, worse); !errors.Is(err, jupiter_autotrade.ErrStoreInvalid) {
		t.Fatalf("accepted sale below quoted proceeds: %v", err)
	}
	expiry := time.Now().Add(time.Second)
	trade.ExpiresAt = expiry
	quote.ObservedAt = time.Now().Add(-5 * time.Minute)
	quote.ProviderExpiresAt = &expiry
	if err := control.Stage(ctx, mode, trade, quote); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(expiry) + 10*time.Millisecond)
	request("POST", "reviews/"+trade.IntentID, `{"approve":true}`, true, 204, nil)
	if err := control.Dispatch(ctx, trade.IntentID, func(_ context.Context, review jupiter_autotrade.Review) (string, error) {
		if review.Trade.Side != "SELL" || review.Limit.MinOut != "10000000" || !review.Trade.ExpiresAt.After(expiry) {
			t.Fatal("old proposal did not authorize a fresh SELL at the reviewed price")
		}
		return "price_limit_not_met", nil
	}); err != nil {
		t.Fatal(err)
	}
	request("GET", "reviews", "", true, 200, &result)
	if result.Review != nil || result.Result == nil || result.Result.ID != trade.IntentID || result.Result.Status != "price_limit_not_met" {
		t.Fatalf("missing rejection for an unfavorable refreshed SELL: %+v", result.Result)
	}
	trade.IntentID = "4316de23-e638-4d7f-ac16-a3d8d8a93620"
	trade.ExpiresAt = time.Now().Add(time.Minute)
	if err := control.Stage(ctx, mode, trade, quote); err != nil {
		t.Fatal(err)
	}
	declinedPath := "reviews/" + trade.IntentID
	request("POST", declinedPath, `{"approve":false}`, true, 204, nil)
	request("POST", declinedPath, `{"approve":true}`, true, 409, nil)
}

func TestScheduledTradeApprovalAndAutomaticModes(t *testing.T) {
	ctx := t.Context()
	dsn := fixtureJournalURL(t)
	if err := jupiter_autotrade.MigratePostgres(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	store, err := jupiter_autotrade.OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	swap := newExecutionSwap(t, true)
	owner := solana.MustPublicKeyFromBase58(swap.approval.Owner)
	control, err := store.OpenControl(ctx, owner.String(), jupiter_autotrade.TradeMode{Manual: true, Live: true})
	if err != nil {
		t.Fatal(err)
	}
	ata := func(mint string, program solana.PublicKey, decimals uint8, amount string) solana_balance.TokenAccount {
		address, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, solana.MustPublicKeyFromBase58(mint), program)
		if err != nil {
			t.Fatal(err)
		}
		return solana_balance.TokenAccount{Address: address.String(), Mint: mint, Decimals: decimals, AmountRaw: amount, State: "initialized"}
	}
	wallet := solana_balance.Snapshot{Owner: owner.String(), Network: quotes.SolanaMainnet, Commitment: "finalized",
		Native: solana_balance.NativeSnapshot{Slot: 40, AmountLamports: "30000000"},
		TokenPrograms: []solana_balance.TokenProgramSnapshot{
			{ProgramID: solana.TokenProgramID.String(), Slot: 40,
				Accounts: []solana_balance.TokenAccount{ata(usdcMint, solana.TokenProgramID, 6, "10000000")}},
			{ProgramID: solana.Token2022ProgramID.String(), Slot: 40,
				Accounts: []solana_balance.TokenAccount{ata(nvdaMint, solana.Token2022ProgramID, 8, "0")}},
		},
	}
	_, prepared := controlQuote(owner.String())
	executor := &controlledExecutor{quote: prepared, wire: swap.wire}
	runner, err := jupiter_autotrade.NewRunner(owner.String(), func(context.Context) (jupiter_autotrade.Wallet, error) {
		wallet.ObservedAt = time.Now().UTC()
		return jupiter_autotrade.WalletFromSnapshot(wallet)
	}, func(_ context.Context, slot time.Time, wallet jupiter_autotrade.Wallet) (jupiter_autotrade.Signal, error) {
		side, amount := "BUY", wallet.USDC
		if wallet.NVDAx != 0 {
			side, amount = "SELL", wallet.NVDAx
		}
		return jupiter_autotrade.Signal{
			ID: "candidate-" + strconv.FormatInt(slot.Unix(), 10), Owner: wallet.Owner, SnapshotSHA256: wallet.SnapshotSHA256,
			Side: side, RawAmount: strconv.FormatUint(amount, 10), MaxExecutionCostBPS: 100, ExpiresAt: time.Now().Add(time.Minute),
		}, nil
	}, store, executor)
	if err != nil {
		t.Fatal(err)
	}
	if err := runner.EnableControl(control); err != nil {
		t.Fatal(err)
	}
	slot := time.Now().UTC().Truncate(time.Minute).Add(-10 * time.Minute)
	if status, err := runner.Tick(ctx, slot); err != nil || status != "awaiting_approval" {
		t.Fatalf("manual BUY: %s (%v)", status, err)
	}
	waiting, err := control.Waiting(ctx)
	if err != nil || waiting == nil {
		t.Fatalf("missing approval: %v", err)
	}
	if _, err := runner.DispatchApproved(ctx, waiting.ID); !errors.Is(err, jupiter_autotrade.ErrReviewUnavailable) {
		t.Fatalf("unapproved quote dispatched: %v", err)
	}
	if executor.staged != 1 || executor.sent != 0 || len(executor.automaticSides) != 0 {
		t.Fatalf("external execution occurred before approval: %+v", executor)
	}
	if err := control.Decide(ctx, waiting.ID, true); err != nil {
		t.Fatal(err)
	}
	if status, err := runner.DispatchApproved(ctx, waiting.ID); err != nil || status != jupiter_autotrade.OutcomeSettled {
		t.Fatalf("approved BUY: %s (%v)", status, err)
	}
	if executor.approvedLimit.MinOut != prepared.MinOutAmount || executor.staged != 1 || executor.sent != 1 {
		t.Fatal("approved execution lost the limit or failed to submit")
	}
	wallet.TokenPrograms[1].Accounts[0].AmountRaw = prepared.OutAmount
	executor.quote.InputMint, executor.quote.OutputMint = executor.quote.OutputMint, executor.quote.InputMint
	executor.quote.OutAmount, executor.quote.MinOutAmount = "10000000", "10000000"
	executor.rejectPrice = true
	if status, err := runner.Tick(ctx, slot.Add(time.Minute)); err != nil || status != "awaiting_approval" {
		t.Fatalf("manual SELL: %s (%v)", status, err)
	}
	sell, err := control.Waiting(ctx)
	if err != nil || sell == nil {
		t.Fatalf("missing SELL approval: %v", err)
	}
	if err := control.Decide(ctx, sell.ID, true); err != nil {
		t.Fatal(err)
	}
	if status, err := runner.DispatchApproved(ctx, sell.ID); err != nil || status != "price_limit_not_met" || executor.sent != 1 {
		t.Fatalf("unfavorable SELL was not stopped: %s (%v)", status, err)
	}
	if _, err := control.Set(ctx, "manual", false); err != nil {
		t.Fatal(err)
	}
	if status, err := runner.Tick(ctx, slot.Add(2*time.Minute)); err != nil || status != "candidate_rejected" {
		t.Fatalf("automatic SELL: %s (%v)", status, err)
	}
	wallet.TokenPrograms[1].Accounts[0].AmountRaw = "0"
	if status, err := runner.Tick(ctx, slot.Add(3*time.Minute)); err != nil || status != "candidate_rejected" {
		t.Fatalf("automatic BUY: %s (%v)", status, err)
	}
	if strings.Join(executor.automaticSides, ",") != "SELL,BUY" || executor.staged != 2 {
		t.Fatalf("automatic mode did not prepare both sides directly: %+v", executor)
	}
	if _, err := control.Set(ctx, "manual", true); err != nil {
		t.Fatal(err)
	}
	manualRequest := jupiter_autotrade.ManualBuyRequest{
		ID: "9de6c892-015e-409b-abc5-7ceface87ba0", Symbol: "NVDA", RawAmount: "10000000",
	}
	if err := control.RequestBuy(ctx, manualRequest); err != nil {
		t.Fatal(err)
	}
	manual, err := control.NextManualBuy(ctx)
	if err != nil || manual == nil {
		t.Fatalf("missing manual request: %+v %v", manual, err)
	}
	wallet.ObservedAt = time.Now().UTC()
	snapshot, err := jupiter_autotrade.WalletFromSnapshot(wallet)
	if err != nil {
		t.Fatal(err)
	}
	status, err := control.StageManualBuy(ctx, *manual, nvdaMint, snapshot, func(_ context.Context, trade jupiter_autotrade.Trade) (jupiter.PreparedSwap, error) {
		if trade.IntentID != manualRequest.ID || trade.Side != "BUY" || trade.AssetMint != nvdaMint || trade.RawAmount != manualRequest.RawAmount {
			t.Fatalf("manual request lost its exact terms: %+v", trade)
		}
		return prepared, nil
	})
	if err != nil || status != jupiter_autotrade.ManualBuyStaged {
		t.Fatalf("manual buy without research: %s (%v)", status, err)
	}
	if err := control.FinishManualBuy(ctx, *manual, status); err != nil {
		t.Fatal(err)
	}
	review, err := control.Waiting(ctx)
	if err != nil || review == nil || review.ID != manualRequest.ID || executor.sent != 1 {
		t.Fatalf("manual order must wait for owner confirmation: %+v %v", review, err)
	}
	if err := control.Decide(ctx, review.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := runner.DispatchApproved(ctx, review.ID); !errors.Is(err, jupiter_autotrade.ErrReviewUnavailable) {
		t.Fatalf("declined manual purchase became dispatchable: %v", err)
	}
}

type controlledExecutor struct {
	quote          jupiter.PreparedSwap
	approvedLimit  jupiter_autotrade.PriceLimit
	rejectPrice    bool
	automaticSides []string
	staged, sent   int
	wire           string
}

func (e *controlledExecutor) QuoteForReview(_ context.Context, trade jupiter_autotrade.Trade) (jupiter.PreparedSwap, error) {
	e.staged++
	e.quote.Side, e.quote.InAmount = trade.Side, trade.RawAmount
	return e.quote, nil
}

func (e *controlledExecutor) PrepareApproved(_ context.Context, review jupiter_autotrade.Review) (jupiter_execution.Request, error) {
	e.approvedLimit = review.Limit
	if e.rejectPrice {
		return jupiter_execution.Request{}, errors.Join(jupiter_autotrade.ErrTradeRejected, jupiter_autotrade.ErrReviewPrice)
	}
	return jupiter_execution.Request{SignedTransaction: e.wire}, nil
}

func (e *controlledExecutor) Prepare(_ context.Context, trade jupiter_autotrade.Trade) (jupiter_execution.Request, error) {
	e.automaticSides = append(e.automaticSides, trade.Side)
	return jupiter_execution.Request{}, jupiter_autotrade.ErrTradeRejected
}

func (e *controlledExecutor) Submit(context.Context, jupiter_execution.Request) error {
	e.sent++
	return nil
}

func (e *controlledExecutor) Reconcile(context.Context, jupiter_autotrade.Trade, string) (string, error) {
	return jupiter_autotrade.OutcomeSettled, nil
}

func TestApprovedTradeRequestsFreshPriceAtLimit(t *testing.T) {
	owner := solana.NewWallet().PublicKey().String()
	now := time.Now().UTC()
	buy := jupiter_verify.RoutePolicy{
		Owner: owner, InputMint: usdcMint, OutputMint: nvdaMint, InputDecimals: 6, OutputDecimals: 8,
		MaximumFeeLamports: "5000", MaximumSlippageBPS: 10, ExecutionTransport: jupiter.SolanaRPCTransport,
		ExpiresAt: now.Add(5 * time.Minute),
		NVDAxCLMM: &jupiter_verify.NVDAxCLMMProfile{RouteInstructionFormat: jupiter_verify.NVDAxRouteV2Format},
	}
	sell := buy
	sell.InputMint, sell.OutputMint, sell.InputDecimals, sell.OutputDecimals = nvdaMint, usdcMint, 8, 6
	document := jupiter_signing.OwnerPolicyDocument{
		SchemaVersion: "3", Owner: owner, ExpiresAt: now.Add(time.Hour), AllowAutomation: true,
		AutomationBudget: &jupiter_signing.AutomationBudget{
			MaximumTrades: 1, MaximumInputAmountByMint: map[string]string{usdcMint: "10000000", nvdaMint: "10000000"},
			MaximumTotalFeeLamports: "5000",
		},
	}
	for _, route := range []jupiter_verify.RoutePolicy{buy, sell} {
		hash, err := jupiter_signing.RouteProfileSHA256(route)
		if err != nil {
			t.Fatal(err)
		}
		document.Routes = append(document.Routes, jupiter_signing.RouteLimits{
			ProfileSHA256: hash, MaximumInputAmount: "10000000", MinimumOutputNumerator: "1",
			MinimumOutputDenominator: "100", MaximumFeeLamports: "5000", MaximumSlippageBPS: 10,
		})
	}
	raw, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	key, secret, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(secret)
	policy, err := jupiter_signing.VerifyOwnerPolicy(raw, ed25519.Sign(secret, jupiter_signing.OwnerPolicyMessage(raw)), key, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name, side, currentOut string
		unfavorable            bool
	}{
		{"buy_worse", "BUY", "999999", true},
		{"buy_better", "BUY", "1000001", false},
		{"sell_worse", "SELL", "999999", true},
		{"sell_equal", "SELL", "1000000", false},
		{"sell_better", "SELL", "1000001", false},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			trade, fixture := controlQuote(owner)
			trade.Side, trade.RawAmount = scenario.side, "10000000"
			fixture.Side, fixture.OutAmount, fixture.MinOutAmount = scenario.side, scenario.currentOut, scenario.currentOut
			calls := 0
			market := controlQuoteMarket(func(_ context.Context, address string, request jupiter.SwapRequest) (jupiter.PreparedSwap, error) {
				calls++
				if address != owner || request.Side != trade.Side || request.InAmount != trade.RawAmount ||
					request.AssetMint != nvdaMint || request.MinOutAmount != "1000000" || request.SlippageBPS != 0 {
					t.Fatalf("fresh quote skipped the owner's exact-in limit: %+v", request)
				}
				return fixture, nil
			})
			execution, err := jupiter_autotrade.NewExecution(policy, buy, sell, market, controlQuotePreflight{},
				&jupiter_signing.PostgresReservations{}, noControlSignature{t}, &jupiter_execution.Service{}, key,
				func(context.Context, jupiter_autotrade.Trade, jupiter.PreparedSwap) error {
					t.Fatal("invalid fixture must stop at preflight")
					return nil
				})
			if err != nil {
				t.Fatal(err)
			}
			_, err = execution.PrepareApproved(t.Context(), jupiter_autotrade.Review{
				ID: trade.IntentID, Trade: trade, Limit: jupiter_autotrade.PriceLimit{Asset: nvdaMint, MinOut: "1000000", FeeLamports: "5000"},
			})
			if calls != 1 || err == nil || errors.Is(err, jupiter_autotrade.ErrReviewPrice) != scenario.unfavorable ||
				(!scenario.unfavorable && !strings.Contains(err.Error(), "preflight rejected")) {
				t.Fatalf("price check for %s with output %s: %v (%d quote requests)", scenario.side, scenario.currentOut, err, calls)
			}
		})
	}
}

type controlQuoteMarket func(context.Context, string, jupiter.SwapRequest) (jupiter.PreparedSwap, error)

func (market controlQuoteMarket) PrepareSwap(ctx context.Context, owner string, request jupiter.SwapRequest) (jupiter.PreparedSwap, error) {
	return market(ctx, owner, request)
}

type controlQuotePreflight struct {
	jupiter_verify.SigningPreflight
}

func (controlQuotePreflight) Balances(context.Context, bool) (solana_balance.Snapshot, error) {
	return solana_balance.Snapshot{}, errors.New("no chain balances in quote test")
}

type noControlSignature struct{ t *testing.T }

func (signer noControlSignature) Sign(context.Context, jupiter_signing.Request) (jupiter_execution.Request, error) {
	signer.t.Fatal("invalid fixture reached the signer")
	return jupiter_execution.Request{}, nil
}

func controlQuote(owner string) (jupiter_autotrade.Trade, jupiter.PreparedSwap) {
	now := time.Now().UTC()
	trade := jupiter_autotrade.Trade{Owner: owner, Side: "BUY", RawAmount: "10000000",
		WalletSHA256: strings.Repeat("a", 64), DecisionID: "review", Slot: now.Truncate(time.Hour),
		IntentID: "60ce5eae-a076-439b-9069-c2e49af379ea", ReservationID: "342ab285-4268-4bc4-a4bd-1e76944cb460",
		ExpiresAt: now.Add(time.Minute), MaxExecutionCostBPS: 100}
	quote := jupiter.PreparedSwap{Owner: owner, SchemaVersion: "2", Network: "solana-mainnet",
		State: "prepared", ExecutionTransport: jupiter.SolanaRPCTransport, Side: "BUY",
		InAmount: trade.RawAmount, OutAmount: "23456789", MinOutAmount: "23456789",
		InputMint: jupiter_autotrade.USDCMint, OutputMint: jupiter_autotrade.NVDAxMint,
		AssetMint: jupiter_autotrade.NVDAxMint, TransactionBase64: "dW5zaWduZWQ=", SignatureFeeLamports: "5000",
		PriorityFeeLamports: "20", LastValidBlockHeight: "9000", ObservedAt: now}
	return trade, quote
}
