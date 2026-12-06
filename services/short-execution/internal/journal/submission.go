package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Begin durably claims the only network submission for this attempt.
// A caller may send only if Begin returns claimed=true with no error.
func (s *Store) Begin(ctx context.Context, id, signedHash, signature string) (Entry, bool, error) {
	if !attemptIDPattern.MatchString(id) || !digestPattern.MatchString(signedHash) || !signaturePattern.MatchString(signature) {
		return Entry{}, false, ErrInvalid
	}
	claimed := false
	entry, err := s.transition(ctx, id, func(tx pgx.Tx, current Entry) (Entry, error) {
		switch current.Status {
		case Expired:
			return Entry{}, ErrExpired
		case Prepared:
		default:
			if current.SignedHash != signedHash || current.Signature != signature {
				return Entry{}, ErrConflict
			}
			return current, nil
		}
		next, err := scanEntry(tx.QueryRow(ctx, `UPDATE short_execution_attempts
			SET status = 'submitting', signed_hash = $2, signature = $3, updated_at = clock_timestamp()
			WHERE id = $1 AND expires_at > clock_timestamp() RETURNING `+columns, id, signedHash, signature))
		if errors.Is(err, pgx.ErrNoRows) {
			return Entry{}, ErrExpired
		}
		claimed = err == nil
		return next, err
	})
	return entry, claimed && err == nil, err
}

// Record saves an observation from submission without releasing the account.
func (s *Store) Record(ctx context.Context, id, signature string, status Status, orderID string) (Entry, error) {
	if !attemptIDPattern.MatchString(id) || !signaturePattern.MatchString(signature) ||
		(status != Submitted && status != Unknown) ||
		(status == Submitted && !orderIDPattern.MatchString(orderID)) || (status == Unknown && orderID != "") {
		return Entry{}, ErrInvalid
	}
	return s.transition(ctx, id, func(tx pgx.Tx, current Entry) (Entry, error) {
		if current.Signature != signature || (orderID != "" && current.OrderID != "" && current.OrderID != orderID) {
			return Entry{}, ErrConflict
		}
		// A later transport error cannot downgrade an acknowledged submission or finality.
		if current.Status == status || current.Status == Submitted || current.Status == Finalized || current.Status == Failed {
			return current, nil
		}
		return scanEntry(tx.QueryRow(ctx, `UPDATE short_execution_attempts
			SET status = $2, venue_order_id = NULLIF($3, ''), updated_at = clock_timestamp()
			WHERE id = $1 RETURNING `+columns, id, status, orderID))
	})
}

// Finalize stores the adapter's verified on-chain evidence for the same signature.
func (s *Store) Finalize(ctx context.Context, id, signature string, status Status, evidence json.RawMessage) (Entry, error) {
	if !attemptIDPattern.MatchString(id) || !signaturePattern.MatchString(signature) ||
		(status != Finalized && status != Failed) || !validObject(evidence) {
		return Entry{}, ErrInvalid
	}
	return s.transition(ctx, id, func(tx pgx.Tx, current Entry) (Entry, error) {
		if current.Signature != signature {
			return Entry{}, ErrConflict
		}
		if current.Status == Finalized || current.Status == Failed {
			if current.Status != status || !bytes.Equal(current.Evidence, evidence) {
				return Entry{}, ErrConflict
			}
			return current, nil
		}
		return scanEntry(tx.QueryRow(ctx, `UPDATE short_execution_attempts SET status = $2, evidence = $3, updated_at = clock_timestamp()
			WHERE id = $1 RETURNING `+columns, id, status, []byte(evidence)))
	})
}

func (s *Store) transition(ctx context.Context, id string, apply func(pgx.Tx, Entry) (Entry, error)) (Entry, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Entry{}, storageError(ctx, err)
	}
	defer rollback(tx)
	current, err := scanEntry(tx.QueryRow(ctx, `SELECT `+columns+` FROM short_execution_attempts WHERE id = $1 FOR UPDATE`, id))
	if err != nil {
		return Entry{}, storageError(ctx, err)
	}
	entry, err := apply(tx, current)
	if err != nil {
		return Entry{}, storageError(ctx, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Entry{}, storageError(ctx, err)
	}
	return entry, nil
}
