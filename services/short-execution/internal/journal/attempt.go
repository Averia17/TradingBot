package journal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type Status string

const (
	Prepared   Status = "prepared"
	Expired    Status = "expired"
	Submitting Status = "submitting"
	Submitted  Status = "submitted"
	Unknown    Status = "unknown"
	Finalized  Status = "finalized"
	Failed     Status = "failed"
)

var (
	ErrNotFound    = errors.New("short execution attempt not found")
	ErrConflict    = errors.New("short execution attempt conflicts with the journal")
	ErrBusy        = errors.New("short execution account has an unresolved attempt")
	ErrExpired     = errors.New("short execution preparation expired")
	ErrInvalid     = errors.New("invalid short execution attempt")
	ErrUnavailable = errors.New("short execution journal unavailable")

	attemptIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	scopePattern     = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,192}$`)
	digestPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	signaturePattern = regexp.MustCompile(`^([1-9A-HJ-NP-Za-km-z]{64,88}|[0-9a-f]{64})$`)
	orderIDPattern   = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
)

type Draft struct {
	ID         string          `json:"id"`
	Scope      string          `json:"scope"`
	IntentHash string          `json:"intent_hash"`
	Prepared   json.RawMessage `json:"prepared"`
	ExpiresAt  time.Time       `json:"expires_at"`
}

type Entry struct {
	Draft
	Status     Status          `json:"status"`
	SignedHash string          `json:"signed_hash,omitempty"`
	Signature  string          `json:"signature,omitempty"`
	OrderID    string          `json:"venue_order_id,omitempty"`
	Evidence   json.RawMessage `json:"evidence,omitempty"`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
}

const columns = `id, scope, intent_hash, prepared, expires_at, status,
	coalesce(signed_hash, ''), coalesce(signature, ''), coalesce(venue_order_id, ''), evidence, created_at, updated_at`

func (s *Store) Get(ctx context.Context, id string) (Entry, error) {
	if !attemptIDPattern.MatchString(id) {
		return Entry{}, ErrInvalid
	}
	entry, err := scanEntry(s.pool.QueryRow(ctx, `SELECT `+columns+` FROM short_execution_attempts WHERE id = $1`, id))
	return entry, storageError(ctx, err)
}

// Stage claims one unresolved attempt for a scope. The prepared message is immutable.
func (s *Store) Stage(ctx context.Context, draft Draft) (Entry, bool, error) {
	if !attemptIDPattern.MatchString(draft.ID) || !scopePattern.MatchString(draft.Scope) ||
		!digestPattern.MatchString(draft.IntentHash) || !validObject(draft.Prepared) ||
		draft.ExpiresAt.IsZero() || draft.ExpiresAt.UTC().Year() > 9999 {
		return Entry{}, false, ErrInvalid
	}
	draft.ExpiresAt = draft.ExpiresAt.UTC().Truncate(time.Microsecond)
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return Entry{}, false, storageError(ctx, err)
	}
	defer rollback(tx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 737310))`, draft.Scope); err != nil {
		return Entry{}, false, storageError(ctx, err)
	}
	if _, err := tx.Exec(ctx, `UPDATE short_execution_attempts SET status = 'expired', updated_at = clock_timestamp()
		WHERE scope = $1 AND status = 'prepared' AND expires_at <= clock_timestamp()`, draft.Scope); err != nil {
		return Entry{}, false, storageError(ctx, err)
	}
	entry, err := scanEntry(tx.QueryRow(ctx, `INSERT INTO short_execution_attempts
		(id, scope, intent_hash, prepared, expires_at, status)
		SELECT $1, $2, $3, $4, $5::timestamptz, 'prepared'
		WHERE $5::timestamptz > clock_timestamp() AND NOT EXISTS (
			SELECT 1 FROM short_execution_attempts WHERE scope = $2 AND status IN ('prepared', 'submitting', 'submitted', 'unknown')
		)
		ON CONFLICT DO NOTHING RETURNING `+columns, draft.ID, draft.Scope, draft.IntentHash, []byte(draft.Prepared), draft.ExpiresAt))
	if errors.Is(err, pgx.ErrNoRows) {
		prior, err := stageReplay(ctx, tx, draft)
		switch {
		case err == nil:
			entry = prior
		case !errors.Is(err, pgx.ErrNoRows):
			return Entry{}, false, storageError(ctx, err)
		default:
			var expired bool
			if err := tx.QueryRow(ctx, `SELECT $1::timestamptz <= clock_timestamp()`, draft.ExpiresAt).Scan(&expired); err != nil {
				return Entry{}, false, storageError(ctx, err)
			}
			if expired {
				return Entry{}, false, ErrExpired
			}
			return Entry{}, false, ErrBusy
		}
		if err := tx.Commit(ctx); err != nil {
			return Entry{}, false, storageError(ctx, err)
		}
		return entry, false, nil
	}
	if err != nil {
		return Entry{}, false, storageError(ctx, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return Entry{}, false, storageError(ctx, err)
	}
	return entry, true, nil
}

func stageReplay(ctx context.Context, tx pgx.Tx, draft Draft) (Entry, error) {
	prior, err := scanEntry(tx.QueryRow(ctx, `SELECT `+columns+` FROM short_execution_attempts
		WHERE id = $1 OR (scope = $2 AND intent_hash = $3)`, draft.ID, draft.Scope, draft.IntentHash))
	if err != nil {
		return Entry{}, err
	}
	if prior.ID != draft.ID || prior.Scope != draft.Scope || prior.IntentHash != draft.IntentHash ||
		!prior.ExpiresAt.Equal(draft.ExpiresAt) || !bytes.Equal(prior.Prepared, draft.Prepared) {
		return Entry{}, ErrConflict
	}
	return prior, nil
}

func scanEntry(row pgx.Row) (Entry, error) {
	var entry Entry
	var prepared, evidence []byte
	err := row.Scan(&entry.ID, &entry.Scope, &entry.IntentHash, &prepared, &entry.ExpiresAt, &entry.Status,
		&entry.SignedHash, &entry.Signature, &entry.OrderID, &evidence, &entry.CreatedAt, &entry.UpdatedAt)
	if err != nil {
		return Entry{}, err
	}
	entry.Prepared = prepared
	entry.Evidence = evidence
	entry.ExpiresAt = entry.ExpiresAt.UTC()
	entry.CreatedAt = entry.CreatedAt.UTC()
	entry.UpdatedAt = entry.UpdatedAt.UTC()
	return entry, nil
}

func validObject(raw json.RawMessage) bool {
	if len(raw) > 1<<20 {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{' && utf8.Valid(raw) && json.Valid(raw)
}

func storageError(ctx context.Context, err error) error {
	switch {
	case err == nil, errors.Is(err, ErrConflict), errors.Is(err, ErrExpired):
		return err
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, pgx.ErrNoRows):
		return ErrNotFound
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrConflict
	}
	return ErrUnavailable
}
