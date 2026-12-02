package jupiter_execution

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const receiptColumns = `owner, intent_id::text, reservation_id::text, provider_request_id, signature,
	approval_hash, last_valid_block_height, provider_status, provider_code, provider_slot, claimed_at, provider_observed_at,
	settlement_expectation, settlement, failed_settlement, execution_transport`

type Postgres struct {
	pool *pgxpool.Pool
}

func OpenPostgres(ctx context.Context, databaseURL string) (*Postgres, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil || databaseURL == "" {
		return nil, ErrInvalid
	}
	config.MaxConns = 4
	config.ConnConfig.RuntimeParams["synchronous_commit"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, ErrUnavailable
	}
	if _, err := pool.Exec(ctx, "SELECT "+receiptColumns+" FROM jupiter_execution_attempts LIMIT 0"); err != nil {
		pool.Close()
		return nil, ErrUnavailable
	}
	if err := checkAttemptConstraints(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &Postgres{pool: pool}, nil
}

func checkAttemptConstraints(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, `SELECT array_agg(a.attname::text ORDER BY a.attname)
		FROM pg_constraint c
		JOIN pg_index i ON i.indexrelid = c.conindid
		CROSS JOIN LATERAL unnest(c.conkey) AS k(attnum)
		JOIN pg_attribute a ON a.attrelid = c.conrelid AND a.attnum = k.attnum
		WHERE c.conrelid = 'jupiter_execution_attempts'::regclass AND c.contype IN ('p', 'u')
			AND c.convalidated AND NOT c.condeferrable AND i.indisvalid AND i.indisready
		GROUP BY c.oid`)
	if err != nil {
		return ErrUnavailable
	}
	defer rows.Close()
	needed := map[string]bool{"intent_id,owner": true, "reservation_id": true, "provider_request_id": true, "signature": true}
	for rows.Next() {
		var columns []string
		if err := rows.Scan(&columns); err != nil {
			return ErrUnavailable
		}
		delete(needed, strings.Join(columns, ","))
	}
	if rows.Err() != nil || len(needed) != 0 {
		return ErrUnavailable
	}
	var transportBound bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_constraint
		WHERE conrelid = 'jupiter_execution_attempts'::regclass
		AND conname = 'jupiter_execution_transport_identity' AND contype = 'c' AND convalidated)`).Scan(&transportBound); err != nil || !transportBound {
		return ErrUnavailable
	}
	return nil
}

func (db *Postgres) Close() {
	db.pool.Close()
}

func (db *Postgres) lookup(ctx context.Context, owner, intentID string) (record, error) {
	row := db.pool.QueryRow(ctx, "SELECT "+receiptColumns+" FROM jupiter_execution_attempts WHERE owner=$1 AND intent_id=$2",
		owner, intentID)
	return scanReceipt(row)
}

func (db *Postgres) claim(ctx context.Context, candidate record) (record, bool, error) {
	expectation, err := json.Marshal(candidate.expectation)
	if err != nil || candidate.expectation == nil {
		return record{}, false, ErrInvalid
	}
	row := db.pool.QueryRow(ctx, `INSERT INTO jupiter_execution_attempts
		(owner, intent_id, reservation_id, provider_request_id, signature, approval_hash, last_valid_block_height, provider_status, claimed_at, settlement_expectation, execution_transport)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, $7, 'unknown', $8, $9, $10)
		ON CONFLICT (owner, intent_id) DO NOTHING RETURNING `+receiptColumns,
		candidate.Owner, candidate.IntentID, candidate.ReservationID, candidate.ProviderRequestID, candidate.Signature,
		candidate.approvalHash, candidate.LastValidBlockHeight, candidate.ClaimedAt, expectation, candidate.ExecutionTransport)
	attempt, err := scanReceipt(row)
	if !errors.Is(err, ErrNotFound) && !errors.Is(err, ErrConflict) {
		return attempt, err == nil, err
	}
	attempt, err = db.lookup(ctx, candidate.Owner, candidate.IntentID)
	if errors.Is(err, ErrNotFound) {
		return record{}, false, ErrConflict
	}
	return attempt, false, err
}

func (db *Postgres) observe(ctx context.Context, attempt record, observed jupiter.ExecuteObservation, at time.Time) (record, error) {
	var slot *string
	if observed.Slot != nil {
		slot = new(strconv.FormatUint(*observed.Slot, 10))
	}
	row := db.pool.QueryRow(ctx, `UPDATE jupiter_execution_attempts
		SET provider_status=$1, provider_code=$2, provider_slot=$3, provider_observed_at=$4
		WHERE owner=$5 AND intent_id=$6 AND approval_hash=$7 AND provider_observed_at IS NULL
		RETURNING `+receiptColumns,
		observed.Status, observed.Code, slot, at, attempt.Owner, attempt.IntentID, attempt.approvalHash)
	return scanReceipt(row)
}

func (db *Postgres) saveSettlement(ctx context.Context, attempt record, observed solana_balance.Settlement) (solana_balance.Settlement, error) {
	if !attempt.acceptsSettlement(observed) {
		return solana_balance.Settlement{}, solana_balance.ErrSettlementMismatch
	}
	encoded, err := json.Marshal(observed)
	if err != nil {
		return solana_balance.Settlement{}, ErrUnavailable
	}
	row := db.pool.QueryRow(ctx, `UPDATE jupiter_execution_attempts SET settlement=$1
		WHERE owner=$2 AND intent_id=$3 AND approval_hash=$4 AND settlement IS NULL
			AND failed_settlement IS NULL RETURNING `+receiptColumns,
		encoded, attempt.Owner, attempt.IntentID, attempt.approvalHash)
	saved, err := scanReceipt(row)
	if errors.Is(err, ErrNotFound) {
		saved, err = db.lookup(ctx, attempt.Owner, attempt.IntentID)
	}
	if err != nil {
		return solana_balance.Settlement{}, err
	}
	if saved.settlement == nil || saved.approvalHash != attempt.approvalHash || !sameSettlement(*saved.settlement, observed) {
		return solana_balance.Settlement{}, solana_balance.ErrSettlementMismatch
	}
	return *saved.settlement, nil
}

func (db *Postgres) saveFailure(ctx context.Context, attempt record, observed solana_balance.FailedSettlement) (solana_balance.FailedSettlement, error) {
	if !attempt.acceptsFailure(observed) {
		return solana_balance.FailedSettlement{}, solana_balance.ErrSettlementMismatch
	}
	encoded, err := json.Marshal(observed)
	if err != nil {
		return solana_balance.FailedSettlement{}, ErrUnavailable
	}
	row := db.pool.QueryRow(ctx, `UPDATE jupiter_execution_attempts SET failed_settlement=$1
		WHERE owner=$2 AND intent_id=$3 AND approval_hash=$4 AND settlement IS NULL
			AND failed_settlement IS NULL RETURNING `+receiptColumns,
		encoded, attempt.Owner, attempt.IntentID, attempt.approvalHash)
	saved, err := scanReceipt(row)
	if errors.Is(err, ErrNotFound) {
		saved, err = db.lookup(ctx, attempt.Owner, attempt.IntentID)
	}
	if err != nil {
		return solana_balance.FailedSettlement{}, err
	}
	prior := saved.failure
	if prior == nil || saved.approvalHash != attempt.approvalHash || !prior.SameExecution(observed) {
		return solana_balance.FailedSettlement{}, solana_balance.ErrSettlementMismatch
	}
	return *prior, nil
}

func (attempt record) acceptsFailure(observed solana_balance.FailedSettlement) bool {
	return attempt.expectation != nil && observed.Matches(attempt.Signature, attempt.expectation.SignedTransactionSHA256,
		attempt.expectation.MaximumFeeLamports, 1)
}

func sameSettlement(a, b solana_balance.Settlement) bool {
	return a.Signature == b.Signature && a.SignedTransactionSHA256 == b.SignedTransactionSHA256 &&
		a.TransactionSlot == b.TransactionSlot && a.InputAmount == b.InputAmount &&
		a.OutputAmount == b.OutputAmount && a.FeeLamports == b.FeeLamports
}

func (attempt record) acceptsSettlement(observed solana_balance.Settlement) bool {
	expected := attempt.expectation
	if expected == nil || observed.Signature != attempt.Signature ||
		observed.SignedTransactionSHA256 != expected.SignedTransactionSHA256 || observed.InputAmount != expected.InputAmount ||
		observed.TransactionSlot == 0 || observed.ContextSlot < observed.TransactionSlot || observed.ObservedAt.IsZero() {
		return false
	}
	output, validOutput := quotes.PositiveAmount(observed.OutputAmount)
	minimumOutput, validMinimum := quotes.PositiveAmount(expected.MinimumOutputAmount)
	fee, validFee := quotes.PositiveAmount(observed.FeeLamports)
	maximumFee, validMaximum := quotes.PositiveAmount(expected.MaximumFeeLamports)
	return validOutput && validMinimum && output >= minimumOutput && validFee && validMaximum && fee <= maximumFee
}

func scanReceipt(row pgx.Row) (record, error) {
	r := record{Receipt: Receipt{SchemaVersion: "1", Network: quotes.SolanaMainnet}}
	var providerID, slot *string
	var expectation, settlement, failed []byte
	err := row.Scan(&r.Owner, &r.IntentID, &r.ReservationID, &providerID, &r.Signature,
		&r.approvalHash, &r.LastValidBlockHeight, &r.ProviderStatus, &r.ProviderCode,
		&slot, &r.ClaimedAt, &r.ProviderObservedAt, &expectation, &settlement, &failed, &r.ExecutionTransport)
	var pgErr *pgconn.PgError
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return record{}, ErrNotFound
	case errors.As(err, &pgErr) && pgErr.Code == "23505":
		return record{}, ErrConflict
	case err != nil:
		return record{}, ErrUnavailable
	}
	switch r.ExecutionTransport {
	case "":
		if providerID == nil || !ValidProviderRequestID(*providerID) {
			return record{}, ErrUnavailable
		}
		r.ProviderRequestID = *providerID
	case jupiter.SolanaRPCTransport:
		if providerID != nil || r.ProviderCode != nil || slot != nil || r.ProviderStatus == "rejected" || expectation == nil {
			return record{}, ErrUnavailable
		}
		r.SchemaVersion = "2"
	default:
		return record{}, ErrUnavailable
	}
	if slot != nil {
		value, err := strconv.ParseUint(*slot, 10, 64)
		if err != nil {
			return record{}, ErrUnavailable
		}
		r.ProviderSlot = &value
	}
	r.ClaimedAt = r.ClaimedAt.UTC()
	if r.ProviderObservedAt != nil {
		r.ProviderObservedAt = new(r.ProviderObservedAt.UTC())
	}
	if expectation != nil && (json.Unmarshal(expectation, &r.expectation) != nil || r.expectation == nil || !r.expectation.Valid()) {
		return record{}, ErrUnavailable
	}
	if r.ExecutionTransport == jupiter.SolanaRPCTransport && r.expectation.LoadedAddresses == nil {
		return record{}, ErrUnavailable
	}
	if settlement != nil && (json.Unmarshal(settlement, &r.settlement) != nil || r.settlement == nil || !r.acceptsSettlement(*r.settlement)) {
		return record{}, ErrUnavailable
	}
	if failed != nil && (r.settlement != nil || json.Unmarshal(failed, &r.failure) != nil || r.failure == nil || !r.acceptsFailure(*r.failure)) {
		return record{}, ErrUnavailable
	}
	return r, nil
}
