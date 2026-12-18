// Package jupiter_autotrade evaluates one scheduled trading occurrence at a time.
package jupiter_autotrade

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

type Trade struct {
	Owner               string
	AssetMint           string `json:",omitempty"`
	DecisionID          string
	WalletSHA256        string
	Slot                time.Time
	Side                string
	RawAmount           string
	MaxExecutionCostBPS uint16
	IntentID            string
	ReservationID       string
	ExpiresAt           time.Time
	ReviewAfterHours    int    `json:",omitempty"`
	PositionBeforeRaw   string `json:",omitempty"`
}

type Attempt struct {
	Trade
	Signature string
}

type Store interface {
	Pending(context.Context, string) (Attempt, bool, error)
	Claim(context.Context, Trade) (bool, error)
	RecordSignature(context.Context, Trade, string) error
	Finish(context.Context, Trade, string) error
}

type TradeExecutor interface {
	Prepare(context.Context, Trade) (jupiter_execution.Request, error)
	Submit(context.Context, jupiter_execution.Request) error
	Reconcile(context.Context, Trade, string) (string, error)
}

type reviewExecutor interface {
	QuoteForReview(context.Context, Trade) (jupiter.PreparedSwap, error)
	PrepareApproved(context.Context, Review) (jupiter_execution.Request, error)
}

type Wallet struct {
	Owner          string
	AssetMint      string
	SnapshotSHA256 string
	ObservedAt     time.Time
	USDC           uint64
	NVDAx          uint64
	SOL            uint64
	USDCTokenSlot  uint64
	NVDAxTokenSlot uint64
	SOLSlot        uint64
	assets         map[string]Wallet
}

type Signal struct {
	ID                  string
	AssetMint           string
	Owner               string
	SnapshotSHA256      string
	Side                string
	RawAmount           string
	MaxExecutionCostBPS uint16
	ExpiresAt           time.Time
	ReviewAfterHours    int
}

type WalletReader func(context.Context) (Wallet, error)
type Evaluate func(context.Context, time.Time, Wallet) (Signal, error)

var ErrWalletNotReady = errors.New("canonical wallet accounts are unavailable or inactive")
var ErrRecommendation = errors.New("research recommendation does not match the scheduled wallet snapshot")
var ErrActionUnsupported = errors.New("research action is unsupported by the signed trading scope")

// ErrTradeRejected means the attempt was rejected before requesting any reservation or signature.
var ErrTradeRejected = errors.New("trade rejected before reservation")
var ErrExecutionCostLimit = errors.New("execution cost exceeds the research limit")
var ErrExecutionCostUnavailable = errors.New("execution cost unavailable")
var ErrReservationFunds = errors.New("wallet cannot reserve input and fee")

type Runner struct {
	owner    string
	wallet   WalletReader
	research Evaluate
	store    Store
	executor TradeExecutor
	control  *Control
	clock    func() time.Time
	report   func(context.Context, string, string)
	reviews  *positionReviews
}

// EnablePositionReviews uses the durable journals to honor the model's next review time.
func (r *Runner) EnablePositionReviews(store *Postgres, execution *jupiter_execution.Postgres) {
	r.reviews = &positionReviews{store, execution}
}

func (r *Runner) EnableControl(control *Control) error {
	if _, ok := r.executor.(reviewExecutor); !ok || control == nil || r.owner != control.owner {
		return ErrStoreInvalid
	}
	r.control = control
	return nil
}

func NewRunner(owner string, wallet WalletReader, research Evaluate, store Store, executor TradeExecutor) (*Runner, error) {
	if !solana_balance.ValidAddress(owner) || wallet == nil || research == nil || store == nil || executor == nil {
		return nil, errors.New("scheduled trading requires an owner, wallet, research, store and executor")
	}
	return &Runner{owner: owner, wallet: wallet, research: research, store: store, executor: executor, clock: time.Now}, nil
}

func (r *Runner) ReportFailures(report func(context.Context, string, string)) {
	r.report = report
}

func (r *Runner) alert(ctx context.Context, code, reference string) {
	if r.report != nil {
		r.report(ctx, code, reference)
	}
}

// Tick never starts a second candidate while a previous signature needs
// reconciliation. The submission journal, rather than a cron retry, owns send.
func (r *Runner) Tick(ctx context.Context, slot time.Time) (string, error) {
	if pending, ok, err := r.store.Pending(ctx, r.owner); err != nil {
		return "store_unavailable", err
	} else if ok {
		return r.reconcile(ctx, pending)
	}
	var mode TradeMode
	if r.control != nil {
		var err error
		mode, err = r.control.Mode(ctx)
		if err != nil {
			return "control_unavailable", err
		}
		if !mode.Manual && !mode.Live {
			return "disabled", nil
		}
		if mode.Manual {
			review, err := r.control.Waiting(ctx)
			if err != nil || review != nil {
				return "awaiting_approval", err
			}
			approved, err := r.control.Approved(ctx)
			if err != nil || approved != nil {
				return "awaiting_dispatch", err
			}
		}
	}
	now := r.clock().UTC()
	if slot.IsZero() || slot.Location() != time.UTC || !slot.Truncate(time.Minute).Equal(slot) || now.Before(slot) {
		return "invalid_occurrence", errors.New("scheduled occurrence must be a UTC minute in the past")
	}
	wallet, err := r.wallet(ctx)
	if errors.Is(err, ErrWalletNotReady) || (err == nil && (wallet.SOL == 0 || (wallet.USDC == 0 && wallet.NVDAx == 0))) {
		return "unfunded_or_uninitialized", nil
	}
	if err != nil || !r.validWallet(wallet) {
		return "wallet_unavailable", errors.New("could not read a fresh finalized wallet snapshot")
	}
	if r.reviews != nil && wallet.NVDAx != 0 {
		due, err := r.reviews.due(ctx, wallet, now)
		if err != nil {
			return "review_schedule_unavailable", err
		}
		if !due {
			return "review_scheduled", nil
		}
	}
	signal, err := r.research(ctx, slot, wallet)
	if errors.Is(err, ErrActionUnsupported) {
		return "action_unsupported", nil
	}
	if err != nil {
		return "research_unavailable", err
	}
	if signal.ID == "" || signal.Owner != wallet.Owner || signal.SnapshotSHA256 != wallet.SnapshotSHA256 ||
		!r.clock().Before(signal.ExpiresAt) {
		return "research_rejected", ErrRecommendation
	}
	if signal.Side == "HOLD" && signal.RawAmount == "" {
		if r.reviews != nil && wallet.NVDAx != 0 && signal.ReviewAfterHours > 0 {
			fresh, err := r.wallet(ctx)
			if err != nil || !r.validWallet(fresh) || !walletUnchanged(wallet, fresh) || !r.clock().Before(signal.ExpiresAt) {
				return "wallet_changed", ErrRecommendation
			}
			if err := r.reviews.saveHold(ctx, wallet, slot, signal, r.clock().UTC()); err != nil {
				return "review_schedule_unavailable", err
			}
		}
		return "hold", nil
	}
	target, known := wallet.forAsset(signal.AssetMint)
	amount, valid := quotes.PositiveAmount(signal.RawAmount)
	if !known || !valid || signal.MaxExecutionCostBPS > 1000 || !fitsWallet(signal.Side, amount, target) {
		return "research_rejected", ErrRecommendation
	}
	current, err := r.wallet(ctx)
	fresh, known := current.forAsset(signal.AssetMint)
	if err != nil || !known || !r.validWallet(fresh) || current.SnapshotSHA256 != wallet.SnapshotSHA256 ||
		!walletUnchanged(target, fresh) ||
		!r.clock().Before(signal.ExpiresAt) {
		return "wallet_changed", ErrRecommendation
	}
	side := signal.Side
	if side == "REDUCE" {
		side = "SELL"
	}
	if side == "ADD" {
		side = "BUY"
	}
	trade := Trade{
		Owner: r.owner, AssetMint: signal.AssetMint, DecisionID: signal.ID, WalletSHA256: fresh.SnapshotSHA256,
		Slot: slot, Side: side, RawAmount: signal.RawAmount, MaxExecutionCostBPS: signal.MaxExecutionCostBPS,
		IntentID: occurrenceID(r.owner, signal.ID, "intent"), ReservationID: occurrenceID(r.owner, signal.ID, "reservation"),
		ExpiresAt: signal.ExpiresAt.UTC().Truncate(time.Microsecond),
	}
	if signal.ReviewAfterHours > 0 && signal.Side != "SELL" {
		trade.ReviewAfterHours = signal.ReviewAfterHours
		trade.PositionBeforeRaw = strconv.FormatUint(target.NVDAx, 10)
	}
	if r.control == nil {
		return r.execute(ctx, trade, r.executor.Prepare)
	}
	if mode.Manual {
		prepared, err := r.executor.(reviewExecutor).QuoteForReview(ctx, trade)
		if errors.Is(err, ErrTradeRejected) {
			r.alert(ctx, rejectionCode(err), trade.IntentID)
			return "candidate_rejected", nil
		}
		if err == nil {
			err = r.control.Stage(ctx, mode, trade, prepared)
		}
		if errors.Is(err, ErrReviewUnavailable) || errors.Is(err, ErrStoreConflict) {
			return "review_unavailable", nil
		}
		return "awaiting_approval", err
	}
	return r.control.automatic(ctx, mode, func() (string, error) {
		return r.execute(ctx, trade, r.executor.Prepare)
	})
}

func walletUnchanged(previous, current Wallet) bool {
	return previous.SnapshotSHA256 == current.SnapshotSHA256 &&
		current.USDCTokenSlot >= previous.USDCTokenSlot && current.NVDAxTokenSlot >= previous.NVDAxTokenSlot &&
		current.SOLSlot >= previous.SOLSlot
}

func (r *Runner) DispatchApproved(ctx context.Context, id string) (string, error) {
	if r.control == nil {
		return "control_unavailable", ErrStoreInvalid
	}
	status := "approval_unavailable"
	err := r.control.Dispatch(ctx, id, func(ctx context.Context, review Review) (string, error) {
		var err error
		status, err = r.execute(ctx, review.Trade, func(ctx context.Context, _ Trade) (jupiter_execution.Request, error) {
			return r.executor.(reviewExecutor).PrepareApproved(ctx, review)
		})
		return status, err
	})
	return status, err
}

func (r *Runner) execute(ctx context.Context, trade Trade, prepare func(context.Context, Trade) (jupiter_execution.Request, error)) (string, error) {
	if claimed, err := r.store.Claim(ctx, trade); err != nil {
		return "claim_unavailable", err
	} else if !claimed {
		return "already_claimed", nil
	}
	request, err := prepare(ctx, trade)
	if errors.Is(err, ErrTradeRejected) {
		finishErr := r.store.Finish(ctx, trade, OutcomeCancelled)
		if finishErr != nil {
			r.alert(ctx, "attempt_close_failed", trade.IntentID)
			return "pending", finishErr
		}
		if errors.Is(err, ErrReviewPrice) {
			return "price_limit_not_met", nil
		}
		r.alert(ctx, rejectionCode(err), trade.IntentID)
		return "candidate_rejected", nil
	}
	if err != nil {
		r.alert(ctx, "candidate_preparation_failed", trade.IntentID)
		return "pending", err
	}
	signed, err := jupiter.ValidateSignedSwap(request.SignedTransaction, trade.Owner)
	if err != nil {
		r.alert(ctx, "invalid_signed_candidate", trade.IntentID)
		return "pending", err
	}
	if err := r.store.RecordSignature(ctx, trade, signed.Signature); err != nil {
		r.alert(ctx, "signature_journal_unavailable", trade.IntentID)
		return "pending", err
	}
	if err := r.executor.Submit(ctx, request); err != nil {
		r.alert(ctx, "submission_unknown", trade.IntentID)
		return "pending", err
	}
	return r.reconcile(ctx, Attempt{Trade: trade, Signature: signed.Signature})
}

func rejectionCode(err error) string {
	switch {
	case errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted):
		return "signing_budget_exhausted"
	case errors.Is(err, jupiter_verify.ErrExecutionFeeLimit):
		return "execution_fee_limit"
	case errors.Is(err, jupiter_verify.ErrXStockMintStateChanged):
		return "mint_state_changed"
	case errors.Is(err, ErrExecutionCostLimit):
		return "execution_cost_limit"
	case errors.Is(err, ErrExecutionCostUnavailable):
		return "execution_cost_unavailable"
	case errors.Is(err, ErrReservationFunds):
		return "reservation_funds_insufficient"
	default:
		return "candidate_rejected"
	}
}

func (r *Runner) reconcile(ctx context.Context, attempt Attempt) (string, error) {
	status, err := ReconcileAttempt(ctx, r.store, r.executor.Reconcile, attempt)
	if status == OutcomeFailed {
		r.alert(ctx, "execution_failed", attempt.IntentID)
	} else if err != nil {
		r.alert(ctx, "reconciliation_failed", attempt.IntentID)
	}
	return status, err
}

func ReconcileAttempt(ctx context.Context, store Store, reconcile func(context.Context, Trade, string) (string, error), attempt Attempt) (string, error) {
	if attempt.Signature == "" {
		return "pending", nil
	}
	outcome, err := reconcile(ctx, attempt.Trade, attempt.Signature)
	if err != nil || outcome == "pending" {
		return "pending", err
	}
	if outcome != OutcomeSettled && outcome != OutcomeFailed {
		return "pending", errors.New("invalid reconciliation outcome")
	}
	if err := store.Finish(ctx, attempt.Trade, outcome); err != nil {
		return "pending", err
	}
	return outcome, nil
}

func (r *Runner) validWallet(wallet Wallet) bool {
	return validWallet(wallet, r.owner, r.clock().UTC())
}

func validWallet(wallet Wallet, owner string, now time.Time) bool {
	return wallet.Owner == owner && wallet.SnapshotSHA256 == walletFingerprint(wallet) &&
		wallet.SOLSlot > 0 && wallet.USDCTokenSlot > 0 && wallet.NVDAxTokenSlot > 0 &&
		!wallet.ObservedAt.After(now) && now.Sub(wallet.ObservedAt) <= 15*time.Second
}

func fitsWallet(side string, amount uint64, wallet Wallet) bool {
	switch side {
	case "BUY":
		return wallet.NVDAx == 0 && amount <= wallet.USDC
	case "ADD":
		return wallet.NVDAx > 0 && amount <= wallet.USDC
	case "SELL":
		return wallet.NVDAx > 0 && amount == wallet.NVDAx
	case "REDUCE":
		return amount < wallet.NVDAx
	default:
		return false
	}
}

func occurrenceID(owner, decision, kind string) string {
	digest := sha256.Sum256([]byte("tradingbot/jupiter-autotrade/v1/" + kind + "/" + owner + "/" + decision))
	digest[6] = (digest[6] & 15) | 128
	digest[8] = (digest[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
}

// Slot is tracked independently so a new finalized slot with the same amounts
// can confirm that no funds or positions changed while research ran.
func walletFingerprint(wallet Wallet) string {
	payload := "tradingbot/jupiter-autotrade-wallet/v1/" + wallet.Owner + "/" +
		strconv.FormatUint(wallet.USDC, 10) + "/" + strconv.FormatUint(wallet.NVDAx, 10) + "/" + strconv.FormatUint(wallet.SOL, 10)
	if wallet.AssetMint != "" && wallet.AssetMint != NVDAxMint {
		payload += "/" + wallet.AssetMint
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
}
