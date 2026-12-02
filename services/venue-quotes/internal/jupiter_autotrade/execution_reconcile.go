package jupiter_autotrade

import (
	"context"
	"errors"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/solana_balance"
)

type reconciliationChain interface {
	Balances(context.Context, bool) (solana_balance.Snapshot, error)
}

type reconciliationAccounts interface {
	ImportWalletSnapshot(context.Context, solana_balance.Snapshot) error
	ReconcileSwap(context.Context, string, string, jupiter_signing.FinalizedSettlementReader) error
	ReconcileFailedSwap(context.Context, string, string, jupiter_signing.FinalizedFailureReader) error
}

type reconciliationReader interface {
	jupiter_signing.FinalizedSettlementReader
	jupiter_signing.FinalizedFailureReader
}

// SettlementReconciler needs only chain, journal and account-writer access.
// It continues after the owner's permission to make new trades has expired.
type SettlementReconciler struct {
	owner    string
	chain    reconciliationChain
	accounts reconciliationAccounts
	reader   reconciliationReader
}

func NewSettlementReconciler(owner string, chain reconciliationChain, accounts *jupiter_signing.PostgresReservations,
	reader reconciliationReader,
) (*SettlementReconciler, error) {
	if !solana_balance.ValidAddress(owner) || chain == nil || accounts == nil || reader == nil {
		return nil, errors.New("automatic reconciliation requires a known owner, finalized chain and journals")
	}
	return &SettlementReconciler{owner: owner, chain: chain, accounts: accounts, reader: reader}, nil
}

// Reconcile only consults the durable execution journal and validated
// finalized chain proofs. It never submits or settles an unknown signature.
func (r *SettlementReconciler) Reconcile(ctx context.Context, trade Trade, signature string) (string, error) {
	if trade.Owner != r.owner || !jupiter_execution.ValidID(trade.IntentID) ||
		!jupiter_execution.ValidID(trade.ReservationID) || signature == "" {
		return "pending", errors.New("invalid automatic reconciliation identity")
	}
	proof, err := r.reader.Settlement(ctx, trade.IntentID)
	switch {
	case errors.Is(err, jupiter_execution.ErrNotFound), errors.Is(err, solana_balance.ErrSettlementPending):
		return "pending", nil
	case errors.Is(err, solana_balance.ErrSettlementFailed):
		return r.reconcileFailure(ctx, trade, signature)
	case err != nil || proof.Signature != signature:
		return "pending", errors.New("automatic transaction settlement is unavailable or mismatched")
	}
	if err := r.importSnapshot(ctx); err != nil {
		return "pending", err
	}
	if err := r.accounts.ReconcileSwap(ctx, trade.IntentID, trade.ReservationID, r.reader); err != nil {
		return "pending", errors.New("account writer could not reconcile the finalized swap")
	}
	return OutcomeSettled, nil
}

func (r *SettlementReconciler) reconcileFailure(ctx context.Context, trade Trade, signature string) (string, error) {
	proof, err := r.reader.FailedSettlement(ctx, trade.IntentID)
	if err != nil || proof.Signature != signature {
		return "pending", errors.New("automatic transaction failure proof is unavailable or mismatched")
	}
	if err := r.importSnapshot(ctx); err != nil {
		return "pending", err
	}
	if err := r.accounts.ReconcileFailedSwap(ctx, trade.IntentID, trade.ReservationID, r.reader); err != nil {
		return "pending", errors.New("account writer could not reconcile the finalized fee")
	}
	return OutcomeFailed, nil
}

func (r *SettlementReconciler) importSnapshot(ctx context.Context) error {
	snapshot, err := r.chain.Balances(ctx, true)
	if err != nil || r.accounts.ImportWalletSnapshot(ctx, snapshot) != nil {
		return errors.New("could not refresh the finalized wallet for reconciliation")
	}
	return nil
}
