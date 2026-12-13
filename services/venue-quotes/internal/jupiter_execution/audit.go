package jupiter_execution

import (
	"context"
	"time"

	"tradingbot/venue-quotes/internal/solana_balance"
)

// AuditEvidence is a read-only projection of already persisted proof.
type AuditEvidence struct {
	ReservationID string
	Signature     string
	ClaimedAt     time.Time
	Expectation   *solana_balance.SettlementExpectation
	Settlement    *solana_balance.Settlement
	Failure       *solana_balance.FailedSettlement
}

func (db *Postgres) AuditEvidence(ctx context.Context, owner, intent string) (AuditEvidence, error) {
	if !solana_balance.ValidAddress(owner) || !ValidID(intent) {
		return AuditEvidence{}, ErrInvalid
	}
	row, err := db.lookup(ctx, owner, intent)
	if err != nil {
		return AuditEvidence{}, err
	}
	return AuditEvidence{ReservationID: row.ReservationID, Signature: row.Signature, ClaimedAt: row.ClaimedAt,
		Expectation: row.expectation, Settlement: row.settlement, Failure: row.failure}, nil
}
