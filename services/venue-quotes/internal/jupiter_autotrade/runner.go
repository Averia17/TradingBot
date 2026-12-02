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
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

type Trade struct {
	Owner               string
	DecisionID          string
	WalletSHA256        string
	Slot                time.Time
	Side                string
	RawAmount           string
	MaxExecutionCostBPS uint16
	IntentID            string
	ReservationID       string
	ExpiresAt           time.Time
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

type Wallet struct {
	Owner          string
	SnapshotSHA256 string
	ObservedAt     time.Time
	USDC           uint64
	NVDAx          uint64
	SOL            uint64
	USDCTokenSlot  uint64
	NVDAxTokenSlot uint64
	SOLSlot        uint64
}

type Signal struct {
	ID                  string
	Owner               string
	SnapshotSHA256      string
	Side                string
	RawAmount           string
	MaxExecutionCostBPS uint16
	ExpiresAt           time.Time
}

type WalletReader func(context.Context) (Wallet, error)
type Evaluate func(context.Context, time.Time, Wallet) (Signal, error)

var ErrWalletNotReady = errors.New("canonical wallet accounts are unavailable or inactive")
var ErrRecommendation = errors.New("research recommendation does not match the scheduled wallet snapshot")
var ErrActionUnsupported = errors.New("research action is unsupported by the signed trading scope")

// ErrTradeRejected means the attempt was rejected before requesting any reservation or signature.
var ErrTradeRejected = errors.New("trade rejected before reservation")

type Runner struct {
	owner    string
	wallet   WalletReader
	research Evaluate
	store    Store
	executor TradeExecutor
	clock    func() time.Time
}

func NewRunner(owner string, wallet WalletReader, research Evaluate, store Store, executor TradeExecutor) (*Runner, error) {
	if !solana_balance.ValidAddress(owner) || wallet == nil || research == nil || store == nil || executor == nil {
		return nil, errors.New("scheduled trading requires an owner, wallet, research, store and executor")
	}
	return &Runner{owner: owner, wallet: wallet, research: research, store: store, executor: executor, clock: time.Now}, nil
}

// Tick never starts a second candidate while a previous signature needs
// reconciliation. The submission journal, rather than a cron retry, owns send.
func (r *Runner) Tick(ctx context.Context, slot time.Time) (string, error) {
	if pending, ok, err := r.store.Pending(ctx, r.owner); err != nil {
		return "store_unavailable", err
	} else if ok {
		return r.reconcile(ctx, pending)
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
		return "hold", nil
	}
	amount, valid := quotes.PositiveAmount(signal.RawAmount)
	if !valid || signal.MaxExecutionCostBPS > 1000 || !fitsWallet(signal.Side, amount, wallet) {
		return "research_rejected", ErrRecommendation
	}
	fresh, err := r.wallet(ctx)
	if err != nil || !r.validWallet(fresh) || fresh.SnapshotSHA256 != wallet.SnapshotSHA256 ||
		fresh.USDCTokenSlot < wallet.USDCTokenSlot || fresh.NVDAxTokenSlot < wallet.NVDAxTokenSlot || fresh.SOLSlot < wallet.SOLSlot ||
		!r.clock().Before(signal.ExpiresAt) {
		return "wallet_changed", ErrRecommendation
	}
	side := signal.Side
	if side == "REDUCE" {
		side = "SELL"
	}
	trade := Trade{
		Owner: r.owner, DecisionID: signal.ID, WalletSHA256: fresh.SnapshotSHA256,
		Slot: slot, Side: side, RawAmount: signal.RawAmount, MaxExecutionCostBPS: signal.MaxExecutionCostBPS,
		IntentID: occurrenceID(r.owner, signal.ID, "intent"), ReservationID: occurrenceID(r.owner, signal.ID, "reservation"),
		ExpiresAt: signal.ExpiresAt.UTC().Truncate(time.Microsecond),
	}
	if claimed, err := r.store.Claim(ctx, trade); err != nil {
		return "claim_unavailable", err
	} else if !claimed {
		return "already_claimed", nil
	}
	request, err := r.executor.Prepare(ctx, trade)
	if errors.Is(err, ErrTradeRejected) {
		if finishErr := r.store.Finish(ctx, trade, OutcomeCancelled); finishErr != nil {
			return "pending", finishErr
		}
		return "candidate_rejected", nil
	}
	if err != nil {
		return "pending", err
	}
	signed, err := jupiter.ValidateSignedSwap(request.SignedTransaction, trade.Owner)
	if err != nil {
		return "pending", err
	}
	if err := r.store.RecordSignature(ctx, trade, signed.Signature); err != nil {
		return "pending", err
	}
	if err := r.executor.Submit(ctx, request); err != nil {
		return "pending", err
	}
	return r.reconcile(ctx, Attempt{Trade: trade, Signature: signed.Signature})
}

func (r *Runner) reconcile(ctx context.Context, attempt Attempt) (string, error) {
	return ReconcileAttempt(ctx, r.store, r.executor.Reconcile, attempt)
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
	now := r.clock().UTC()
	return wallet.Owner == r.owner && wallet.SnapshotSHA256 == walletFingerprint(wallet) &&
		wallet.SOLSlot > 0 && wallet.USDCTokenSlot > 0 && wallet.NVDAxTokenSlot > 0 &&
		!wallet.ObservedAt.After(now) && now.Sub(wallet.ObservedAt) <= 15*time.Second
}

func fitsWallet(side string, amount uint64, wallet Wallet) bool {
	switch side {
	case "BUY":
		return wallet.NVDAx == 0 && amount <= wallet.USDC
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
	return fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))
}
