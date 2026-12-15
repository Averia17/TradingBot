package jupiter_autotrade

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

type executionMarket interface {
	PrepareSwap(context.Context, string, jupiter.SwapRequest) (jupiter.PreparedSwap, error)
}

type executionChain interface {
	jupiter_verify.SigningPreflight
	Balances(context.Context, bool) (solana_balance.Snapshot, error)
}

type executionSigner interface {
	Sign(context.Context, jupiter_signing.Request) (jupiter_execution.Request, error)
}

type executionAccounts interface {
	ImportWalletSnapshot(context.Context, solana_balance.Snapshot) error
	ReserveSwap(context.Context, jupiter_signing.Reservation, uint64) error
}

type executionService interface {
	Submit(context.Context, jupiter_execution.Request) (jupiter_execution.Receipt, error)
}

// Execution binds the scheduler to the durable account writer, detached
// signer and direct RPC submission journal. It does not own private keys.
type Execution struct {
	*SettlementReconciler
	policy      jupiter_signing.OwnerPolicy
	scope       []string
	buy         jupiter_verify.RoutePolicy
	sell        jupiter_verify.RoutePolicy
	market      executionMarket
	chain       executionChain
	accounts    executionAccounts
	signer      executionSigner
	executor    executionService
	approvalKey ed25519.PublicKey
	checkCost   func(context.Context, Trade, jupiter.PreparedSwap) error
}

var _ TradeExecutor = (*Execution)(nil)

func NewExecution(policy jupiter_signing.OwnerPolicy, buy, sell jupiter_verify.RoutePolicy,
	market executionMarket, chain executionChain, accounts *jupiter_signing.PostgresReservations,
	signer executionSigner, executor *jupiter_execution.Service, approvalKey ed25519.PublicKey,
	checkCost func(context.Context, Trade, jupiter.PreparedSwap) error, scope ...string,
) (*Execution, error) {
	if !policy.AllowsAutomation() || !validExecutionRoute(buy, policy.Owner(), true) ||
		!validExecutionRoute(sell, policy.Owner(), false) || buy.OutputMint != sell.InputMint ||
		(len(scope) > 0 && !slices.Contains(scope, buy.OutputMint)) || (len(scope) == 0 && buy.OutputMint != NVDAxMint) ||
		market == nil || chain == nil || accounts == nil || signer == nil || executor == nil || checkCost == nil {
		return nil, errors.New("automatic execution requires a signed opt-in, direct buy/sell routes and isolated execution services")
	}
	key, err := jupiter_execution.DecodeApprovalPublicKey(base64.StdEncoding.EncodeToString(approvalKey))
	if err != nil {
		return nil, errors.New("invalid automatic execution approval key")
	}
	reconciler, err := NewSettlementReconciler(policy.Owner(), chain, accounts, executor)
	if err != nil {
		return nil, err
	}
	return &Execution{
		SettlementReconciler: reconciler,
		policy:               policy, buy: cloneExecutionRoute(buy), sell: cloneExecutionRoute(sell), scope: slices.Clone(scope),
		market: market, chain: chain, accounts: accounts, signer: signer, executor: executor, approvalKey: key, checkCost: checkCost,
	}, nil
}

func validExecutionRoute(route jupiter_verify.RoutePolicy, owner string, buy bool) bool {
	_, validFee := quotes.PositiveAmount(route.MaximumFeeLamports)
	if !validFee || owner == "" || route.Owner != owner || route.MaximumSlippageBPS > 10_000 ||
		route.ExecutionTransport != jupiter.SolanaRPCTransport || route.NVDAxCLMM == nil ||
		route.NVDAxCLMM.RouteInstructionFormat != jupiter_verify.NVDAxRouteV2Format || !route.NVDAxCLMM.Venue.Supported() ||
		(route.NVDAxCLMM.Venue != "" && route.NVDAxCLMM.Pool == "") {
		return false
	}
	if buy {
		return route.InputMint == USDCMint && route.InputDecimals == 6 && solana_balance.IsXStockMint(route.OutputMint) && route.OutputDecimals == 8 &&
			(route.OutputMint == NVDAxMint || route.NVDAxCLMM.Pool != "")
	}
	return solana_balance.IsXStockMint(route.InputMint) && route.InputDecimals == 8 && route.OutputMint == USDCMint &&
		route.OutputDecimals == 6 && (route.InputMint == NVDAxMint || route.NVDAxCLMM.Pool != "")
}

func cloneExecutionRoute(route jupiter_verify.RoutePolicy) jupiter_verify.RoutePolicy {
	route.AccountKeys = slices.Clone(route.AccountKeys)
	route.InstructionAccounts = slices.Clone(route.InstructionAccounts)
	if route.NVDAxCLMM != nil {
		profile := *route.NVDAxCLMM
		profile.LoadedAddresses.Writable = slices.Clone(profile.LoadedAddresses.Writable)
		profile.LoadedAddresses.Readonly = slices.Clone(profile.LoadedAddresses.Readonly)
		route.NVDAxCLMM = &profile
	}
	return route
}

// Prepare checks the independent route policy, reserves funds and requests an
// exact signature. The caller must persist the signature before submission.
func (e *Execution) Prepare(ctx context.Context, trade Trade) (jupiter_execution.Request, error) {
	return e.prepare(ctx, trade, nil)
}

func (e *Execution) QuoteForReview(ctx context.Context, trade Trade) (jupiter.PreparedSwap, error) {
	request, _, _, _, err := e.prepareReservation(ctx, trade, nil, true)
	return request.Prepared, err
}

func (e *Execution) PrepareApproved(ctx context.Context, review Review) (jupiter_execution.Request, error) {
	if !review.Limit.valid() || review.Limit.Asset != e.buy.OutputMint {
		return jupiter_execution.Request{}, fmt.Errorf("%w: approved asset has no matching route", ErrTradeRejected)
	}
	return e.prepare(ctx, review.Trade, &review.Limit)
}

func (e *Execution) prepare(ctx context.Context, trade Trade, approved *PriceLimit) (jupiter_execution.Request, error) {
	ctx, cancel := context.WithDeadline(ctx, trade.ExpiresAt)
	defer cancel()
	request, reservation, verified, slot, err := e.prepareReservation(ctx, trade, approved, false)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	if err := e.accounts.ReserveSwap(ctx, reservation, slot); err != nil {
		if errors.Is(err, jupiter_signing.ErrInsufficientReservationFunds) {
			return jupiter_execution.Request{}, fmt.Errorf("%w: %w", ErrTradeRejected, ErrReservationFunds)
		}
		return jupiter_execution.Request{}, errors.New("automatic trade reservation outcome needs reconciliation")
	}
	signed, err := e.signer.Sign(ctx, request)
	if errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted) {
		return jupiter_execution.Request{}, fmt.Errorf("%w: %w", ErrTradeRejected, err)
	}
	if err != nil {
		return jupiter_execution.Request{}, errors.New("automatic signer did not release a verified approval")
	}
	if !e.validSigned(request, reservation.Route.ExpiresAt, verified, signed) {
		return jupiter_execution.Request{}, errors.New("automatic signer returned a mismatched approval")
	}
	return signed, nil
}

func (e *Execution) prepareReservation(ctx context.Context, trade Trade, approved *PriceLimit, forReview bool) (
	jupiter_signing.Request, jupiter_signing.Reservation, jupiter_verify.VerifiedSwap, uint64, error,
) {
	var request jupiter_signing.Request
	var reservation jupiter_signing.Reservation
	var verified jupiter_verify.VerifiedSwap
	rejected := func(message string) (jupiter_signing.Request, jupiter_signing.Reservation, jupiter_verify.VerifiedSwap, uint64, error) {
		return request, reservation, verified, 0, fmt.Errorf("%w: %s", ErrTradeRejected, message)
	}
	amount, amountOK := quotes.PositiveAmount(trade.RawAmount)
	if !e.policy.AllowsAutomation() || trade.Owner != e.policy.Owner() || !amountOK ||
		(trade.AssetMint != "" && trade.AssetMint != e.buy.OutputMint) ||
		!jupiter_execution.ValidID(trade.IntentID) || !jupiter_execution.ValidID(trade.ReservationID) || trade.WalletSHA256 == "" ||
		(trade.Side != "BUY" && trade.Side != "SELL") || !time.Now().Before(trade.ExpiresAt) {
		return rejected("invalid automatic trade")
	}
	route := e.buy
	if trade.Side == "SELL" {
		route = e.sell
	}
	if route.ExpiresAt.IsZero() || trade.ExpiresAt.Before(route.ExpiresAt) {
		route.ExpiresAt = trade.ExpiresAt
	}
	route.ExpiresAt = route.ExpiresAt.UTC()
	floor, err := e.policy.MinimumOutputFor(route, trade.RawAmount, time.Now().UTC())
	if err != nil {
		return rejected("signed policy refused the requested trade")
	}
	if approved != nil {
		ownerFloor, _ := quotes.PositiveAmount(approved.MinOut)
		policyFloor, _ := quotes.PositiveAmount(floor)
		if ownerFloor > policyFloor {
			floor = approved.MinOut
		}
	}
	strict := forReview || approved != nil
	if !strict && route.NVDAxCLMM.Venue == jupiter.FluxBeamVenue {
		return rejected("FluxBeam routes require a manual review")
	}
	route.MaximumSlippageBPS = min(route.MaximumSlippageBPS, jupiter.LiveSlippageLimitBPS)
	if strict {
		route.MaximumSlippageBPS = 0
	}
	ctx, cancel := context.WithDeadline(ctx, route.ExpiresAt)
	defer cancel()
	prepared, err := e.market.PrepareSwap(ctx, trade.Owner, jupiter.SwapRequest{
		Side: trade.Side, AssetMint: e.buy.OutputMint,
		InAmount: trade.RawAmount, MinOutAmount: floor, SlippageBPS: route.MaximumSlippageBPS,
	})
	if approved != nil && errors.Is(err, jupiter.ErrMinimumOutput) {
		return request, reservation, verified, 0, fmt.Errorf("%w: %w", ErrTradeRejected, ErrReviewPrice)
	}
	if err != nil || prepared.Side != trade.Side {
		return rejected("no usable quote from the approved Jupiter route")
	}
	if strict && !fixedPrice(trade, prepared) {
		return rejected("manual approval requires an exact quoted minimum output")
	}
	if approved != nil {
		out, _ := quotes.PositiveAmount(prepared.MinOutAmount)
		required, _ := quotes.PositiveAmount(floor)
		if out < required {
			return request, reservation, verified, 0, fmt.Errorf("%w: %w", ErrTradeRejected, ErrReviewPrice)
		}
	}
	route.InputAmount, route.MinimumOutputAmount = trade.RawAmount, floor
	verified, err = jupiter_verify.VerifyForSigning(ctx, e.chain, prepared, route)
	if err != nil {
		if errors.Is(err, jupiter_verify.ErrExecutionFeeLimit) {
			return request, reservation, verified, 0, fmt.Errorf("%w: %w", ErrTradeRejected, err)
		}
		return rejected("independent transaction preflight rejected the quote")
	}
	if strict {
		// The signer independently enforces the minimum from the fresh quote.
		route.MinimumOutputAmount = prepared.MinOutAmount
	}
	if err := e.checkCost(ctx, trade, prepared); err != nil {
		if !errors.Is(err, ErrExecutionCostLimit) {
			err = ErrExecutionCostUnavailable
		}
		return request, reservation, verified, 0, fmt.Errorf("%w: %w", ErrTradeRejected, err)
	}
	snapshot, err := e.chain.Balances(ctx, true)
	if err != nil {
		return rejected("could not refresh the finalized wallet before reservation")
	}
	var wallet Wallet
	switch {
	case len(e.scope) == 0:
		wallet, err = WalletFromSnapshot(snapshot)
	case trade.AssetMint == "":
		wallet, err = SelectWallet(snapshot, e.scope, trade.Slot)
	default:
		wallet, err = PortfolioWallet(snapshot, e.scope)
		if err == nil {
			var known bool
			wallet, known = wallet.forAsset(trade.AssetMint)
			if !known {
				return rejected("the selected asset conflicts with the current portfolio")
			}
		}
	}
	fee, validFee := quotes.PositiveAmount(route.MaximumFeeLamports)
	// Runner distinguishes full SELL and REDUCE, both encoded as SELL at the venue.
	fits := fitsWallet("BUY", amount, wallet)
	if trade.AssetMint != "" && trade.Side == "BUY" {
		fits = amount <= wallet.USDC
	}
	if trade.Side == "SELL" {
		fits = amount <= wallet.NVDAx
	}
	if err != nil || wallet.Owner != trade.Owner || wallet.AssetMint != e.buy.OutputMint || wallet.SnapshotSHA256 != trade.WalletSHA256 ||
		!fits || !validFee || wallet.SOL < fee {
		return rejected("wallet changed or lacks funds for the trade and maximum fee")
	}
	hash, err := jupiter_signing.PreparedSHA256(prepared)
	if err != nil || (!forReview && e.accounts.ImportWalletSnapshot(ctx, snapshot) != nil) {
		return rejected("could not bind the candidate to a finalized wallet snapshot")
	}
	request = jupiter_signing.Request{IntentID: trade.IntentID, ReservationID: trade.ReservationID, Prepared: prepared}
	reservation = jupiter_signing.Reservation{
		IntentID: trade.IntentID, ReservationID: trade.ReservationID, CandidateSHA256: hash,
		PolicySHA256: e.policy.SHA256(), Route: route,
	}
	return request, reservation, verified, min(wallet.SOLSlot, wallet.USDCTokenSlot, wallet.NVDAxTokenSlot), nil
}

func (e *Execution) validSigned(request jupiter_signing.Request, routeExpiry time.Time,
	verified jupiter_verify.VerifiedSwap, signed jupiter_execution.Request,
) bool {
	approval, err := jupiter_execution.InspectApproval(signed, e.approvalKey, e.policy.Owner(), e.policy.SHA256())
	if err != nil || approval.SchemaVersion != "3" || approval.ExecutionTransport != jupiter.SolanaRPCTransport ||
		approval.IntentID != request.IntentID || approval.ReservationID != request.ReservationID ||
		approval.LastValidBlockHeight != request.Prepared.LastValidBlockHeight {
		return false
	}
	expectedExpiry := routeExpiry
	if provider := request.Prepared.ProviderExpiresAt; provider != nil && provider.Before(expectedExpiry) {
		expectedExpiry = *provider
	}
	if !approval.ExpiresAt.Equal(expectedExpiry) || !time.Now().Before(approval.ExpiresAt) {
		return false
	}
	expectation, err := verified.BindSigned(signed.SignedTransaction)
	return err == nil && reflect.DeepEqual(approval.Settlement, &expectation)
}

func (e *Execution) Submit(ctx context.Context, request jupiter_execution.Request) error {
	if _, err := e.executor.Submit(ctx, request); err != nil {
		return errors.New("automatic transaction submission requires reconciliation")
	}
	return nil
}
