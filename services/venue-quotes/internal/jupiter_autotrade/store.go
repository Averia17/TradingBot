package jupiter_autotrade

import (
	"context"
	_ "embed"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/goware/pgkit/v2"
	"github.com/goware/pgqueue"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

var (
	ErrStoreInvalid     = errors.New("invalid scheduled Jupiter trade")
	ErrStoreConflict    = errors.New("scheduled Jupiter trade identity or state conflicts with the journal")
	ErrStoreUnavailable = errors.New("scheduled Jupiter trade journal unavailable")

	storeDecisionID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	storeWalletHash = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

const (
	OutcomeSettled   = "settled"
	OutcomeFailed    = "failed"
	OutcomeCancelled = "cancelled"
)

//go:embed 001_autotrade_attempts.sql
var autotradeMigration string

//go:embed 002_trade_control.sql
var tradeControlMigration string

//go:embed 003_manual_price_limits.sql
var manualPriceLimitsMigration string

//go:embed 004_research_shadow_windows.sql
var researchShadowWindowsMigration string

//go:embed 005_research_shadow_outcomes.sql
var researchShadowOutcomesMigration string

//go:embed 006_research_shadow_checkpoints.sql
var researchShadowCheckpointsMigration string

//go:embed 007_shadow_entry_variants.sql
var researchShadowVariantsMigration string

//go:embed 008_trade_asset_mint.sql
var tradeAssetMintMigration string

//go:embed 009_position_reviews.sql
var positionReviewsMigration string

//go:embed 010_research_follow_ups.sql
var researchFollowUpsMigration string

//go:embed 011_follow_up_outcomes.sql
var followUpOutcomesMigration string

//go:embed 012_follow_up_shadow_quotes.sql
var followUpShadowQuotesMigration string

//go:embed 013_manual_buy_requests.sql
var manualBuyRequestsMigration string

const (
	storeAttemptColumns = `owner, slot_utc, decision_id, intent_id::text, reservation_id::text,
		side, raw_amount, expires_at, wallet_sha256, max_execution_cost_bps, asset_mint, review_after_hours, position_before_raw, signature`
	storeExactTrade = `owner = $1 AND slot_utc = $2 AND decision_id = $3 AND intent_id = $4
		AND reservation_id = $5 AND side = $6 AND raw_amount = $7 AND expires_at = $8
		AND wallet_sha256 = $9 AND max_execution_cost_bps = $10 AND asset_mint = $11
		AND review_after_hours = $12 AND position_before_raw = $13`
)

// Postgres preserves the autonomous account writer's decisions and the
// checkpoints before submission. The execution journal owns delivery/finality.
type Postgres struct {
	pool  *pgxpool.Pool
	queue *pgqueue.Queue
}

var _ Store = (*Postgres)(nil)

// MigratePostgres applies the autonomous journal migration using an operator
// connection. OpenPostgres independently checks the runtime constraints.
func MigratePostgres(ctx context.Context, databaseURL string) error {
	pool, err := openStorePool(ctx, databaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		return storeDatabaseError(err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('tradingbot:jupiter_autotrade'))`); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, autotradeMigration); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, tradeControlMigration); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, manualPriceLimitsMigration); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, researchShadowWindowsMigration); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, researchShadowOutcomesMigration); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, researchShadowCheckpointsMigration); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, researchShadowVariantsMigration); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, tradeAssetMintMigration); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, positionReviewsMigration); err != nil {
		return storeDatabaseError(err)
	}
	if _, err := tx.Exec(ctx, manualBuyRequestsMigration); err != nil {
		return storeDatabaseError(err)
	}
	queueDDL, err := pgqueue.Migrations.ReadFile("migrations/001_create_tasks.sql")
	if err != nil {
		return err
	}
	queueUp, _, ok := strings.Cut(string(queueDDL), "-- +goose Down")
	if !ok {
		return errors.New("missing pgqueue migration boundary")
	}
	if _, err := tx.Exec(ctx, queueUp+"\n"+researchFollowUpsMigration+"\n"+followUpOutcomesMigration+"\n"+followUpShadowQuotesMigration); err != nil {
		return storeDatabaseError(err)
	}
	if err := tx.Commit(ctx); err != nil {
		return storeDatabaseError(err)
	}
	return nil
}

// OpenPostgres requires the migrated journal and its deduplication constraints.
func OpenPostgres(ctx context.Context, databaseURL string) (*Postgres, error) {
	config, err := storePoolConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	db, err := pgkit.ConnectWithPGX("jupiter-autotrade", config)
	if err != nil {
		return nil, storeDatabaseError(err)
	}
	pool := db.Conn
	if _, err := pool.Exec(ctx, "SELECT "+storeAttemptColumns+
		", claimed_at, outcome, finished_at FROM jupiter_autotrade_attempts LIMIT 0"); err != nil {
		pool.Close()
		return nil, storeDatabaseError(err)
	}
	if err := checkStoreConstraints(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	if _, err := pool.Exec(ctx, "SELECT review_at FROM jupiter_position_review_deferrals LIMIT 0"); err != nil {
		pool.Close()
		return nil, storeDatabaseError(err)
	}
	return &Postgres{pool: pool, queue: pgqueue.New(db)}, nil
}

func openStorePool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	config, err := storePoolConfig(databaseURL)
	if err != nil {
		return nil, err
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, storeDatabaseError(err)
	}
	return pool, nil
}

func storePoolConfig(databaseURL string) (*pgxpool.Config, error) {
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil || databaseURL == "" {
		return nil, ErrStoreInvalid
	}
	config.MaxConns = 4
	config.ConnConfig.RuntimeParams["synchronous_commit"] = "on"
	return config, nil
}

func checkStoreConstraints(ctx context.Context, pool *pgxpool.Pool) error {
	const query = `SELECT
		(SELECT count(DISTINCT pg_get_constraintdef(c.oid)) = 5
			FROM pg_constraint c
			JOIN pg_index i ON i.indexrelid = c.conindid
			WHERE c.conrelid = 'jupiter_autotrade_attempts'::regclass
				AND c.contype IN ('p', 'u') AND c.convalidated AND NOT c.condeferrable
				AND i.indisvalid AND i.indisready
				AND pg_get_constraintdef(c.oid) IN ('PRIMARY KEY (owner, slot_utc)', 'UNIQUE (owner, decision_id)',
					'UNIQUE (intent_id)', 'UNIQUE (reservation_id)', 'UNIQUE (signature)'))
		AND EXISTS (SELECT 1 FROM pg_index i
			WHERE i.indrelid = 'jupiter_autotrade_attempts'::regclass
				AND i.indisunique AND i.indisvalid AND i.indisready AND i.indnatts = 1
				AND pg_get_indexdef(i.indexrelid, 1, TRUE) = 'owner'
				AND pg_get_expr(i.indpred, i.indrelid) = '(outcome IS NULL)')`
	var valid bool
	if err := pool.QueryRow(ctx, query).Scan(&valid); err != nil {
		return storeDatabaseError(err)
	}
	if !valid {
		return ErrStoreUnavailable
	}
	return nil
}

func (store *Postgres) Close() { store.pool.Close() }

// Pending returns the wallet's active attempt even if its signature is empty:
// expiry of the input decision provides no evidence about external effects.
func (store *Postgres) Pending(ctx context.Context, owner string) (Attempt, bool, error) {
	if !validStoreOwner(owner) {
		return Attempt{}, false, ErrStoreInvalid
	}
	attempt, err := scanStoreAttempt(store.pool.QueryRow(ctx, "SELECT "+storeAttemptColumns+
		" FROM jupiter_autotrade_attempts WHERE owner = $1 AND outcome IS NULL", owner))
	if errors.Is(err, pgx.ErrNoRows) {
		return Attempt{}, false, nil
	}
	return attempt, err == nil, err
}

func (store *Postgres) Claim(ctx context.Context, trade Trade) (bool, error) {
	trade, err := normalizeStoreTrade(trade)
	if err != nil {
		return false, err
	}
	tag, err := store.pool.Exec(ctx, `INSERT INTO jupiter_autotrade_attempts
		(owner, slot_utc, decision_id, intent_id, reservation_id, side, raw_amount, expires_at, wallet_sha256,
		 max_execution_cost_bps, asset_mint, review_after_hours, position_before_raw)
		SELECT $1::text, $2::timestamptz, $3::text, $4::uuid, $5::uuid, $6::text, $7::text, $8::timestamptz, $9::text,
			$10::smallint, $11::text, $12::integer, $13::text
		WHERE $2::timestamptz <= statement_timestamp() AND $8::timestamptz > statement_timestamp()
		ON CONFLICT DO NOTHING`, storeTradeArgs(trade)...)
	if err != nil {
		return false, storeDatabaseError(err)
	}
	if tag.RowsAffected() == 1 {
		return true, nil
	}
	// Conflict with an unrelated active trade is a skipped tick. Conflict
	// with an immutable identifier is a replay only for the exact operation.
	rows, err := store.pool.Query(ctx, "SELECT "+storeAttemptColumns+` FROM jupiter_autotrade_attempts
		WHERE (owner = $1 AND (slot_utc = $2 OR decision_id = $3)) OR intent_id = $4 OR reservation_id = $5`,
		storeTradeArgs(trade)[:5]...)
	if err != nil {
		return false, storeDatabaseError(err)
	}
	defer rows.Close()
	for rows.Next() {
		existing, err := scanStoreAttempt(rows)
		if err != nil {
			return false, err
		}
		if existing.Trade != trade {
			return false, ErrStoreConflict
		}
	}
	return false, storeDatabaseError(rows.Err())
}

// RecordSignature durably binds the only signature the scheduler may ask the
// executor to submit. An exact write retry is safe.
func (store *Postgres) RecordSignature(ctx context.Context, trade Trade, signature string) error {
	trade, err := normalizeStoreTrade(trade)
	if err != nil || !validStoreSignature(signature) {
		return ErrStoreInvalid
	}
	tag, err := store.pool.Exec(ctx, `UPDATE jupiter_autotrade_attempts SET signature = $14 WHERE `+
		storeExactTrade+` AND outcome IS NULL AND (signature IS NULL OR signature = $14)`,
		append(storeTradeArgs(trade), signature)...)
	if err != nil {
		return storeDatabaseError(err)
	}
	if tag.RowsAffected() != 1 {
		return ErrStoreConflict
	}
	return nil
}

// Finish is called after authenticated settlement and reservation
// reconciliation. Cancellation is only for a proven pre-signing rejection.
func (store *Postgres) Finish(ctx context.Context, trade Trade, outcome string) error {
	trade, err := normalizeStoreTrade(trade)
	if err != nil || (outcome != OutcomeSettled && outcome != OutcomeFailed && outcome != OutcomeCancelled) {
		return ErrStoreInvalid
	}
	tx, err := store.pool.Begin(ctx)
	if err != nil {
		return storeDatabaseError(err)
	}
	defer rollbackFollowUp(tx, ctx)
	var signature *string
	var manuallyApproved bool
	err = tx.QueryRow(ctx, `UPDATE jupiter_autotrade_attempts
		SET outcome = $14, finished_at = COALESCE(finished_at, clock_timestamp()) WHERE `+
		storeExactTrade+` AND (outcome IS NULL OR outcome = $14) AND (signature IS NULL) = ($14 = 'cancelled')
		RETURNING signature, EXISTS (
			SELECT 1 FROM jupiter_trade_reviews r WHERE r.id=$4::uuid AND r.owner=$1 AND r.status='consumed')`,
		append(storeTradeArgs(trade), outcome)...).Scan(&signature, &manuallyApproved)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrStoreConflict
	}
	if err != nil {
		return storeDatabaseError(err)
	}
	if outcome == OutcomeSettled && !manuallyApproved {
		if _, err := pgqueue.EnqueueTx(ctx, store.queue, tx, settlementNoticeJob,
			Attempt{Trade: trade, Signature: *signature}, pgqueue.WithIgnoreDuplicates()); err != nil {
			return storeDatabaseError(err)
		}
	}
	return storeDatabaseError(tx.Commit(ctx))
}

func scanStoreAttempt(row pgx.Row) (Attempt, error) {
	var attempt Attempt
	var signature *string
	var maxExecutionCostBPS int16
	err := row.Scan(&attempt.Owner, &attempt.Slot, &attempt.DecisionID, &attempt.IntentID,
		&attempt.ReservationID, &attempt.Side, &attempt.RawAmount, &attempt.ExpiresAt, &attempt.WalletSHA256,
		&maxExecutionCostBPS, &attempt.AssetMint, &attempt.ReviewAfterHours, &attempt.PositionBeforeRaw, &signature)
	if errors.Is(err, pgx.ErrNoRows) {
		return Attempt{}, err
	}
	if err != nil {
		return Attempt{}, storeDatabaseError(err)
	}
	attempt.MaxExecutionCostBPS = uint16(maxExecutionCostBPS)
	attempt.Trade, err = normalizeStoreTrade(attempt.Trade)
	if err != nil || (signature != nil && !validStoreSignature(*signature)) {
		return Attempt{}, ErrStoreUnavailable
	}
	if signature != nil {
		attempt.Signature = *signature
	}
	return attempt, nil
}

func normalizeStoreTrade(trade Trade) (Trade, error) {
	_, amountOK := quotes.PositiveAmount(trade.RawAmount)
	position, positionErr := strconv.ParseUint(trade.PositionBeforeRaw, 10, 64)
	trade.Slot = trade.Slot.UTC()
	trade.ExpiresAt = trade.ExpiresAt.UTC().Truncate(time.Microsecond)
	if !validStoreOwner(trade.Owner) || !storeDecisionID.MatchString(trade.DecisionID) || !storeWalletHash.MatchString(trade.WalletSHA256) ||
		(trade.AssetMint != "" && !solana_balance.IsXStockMint(trade.AssetMint)) ||
		trade.ReviewAfterHours < 0 || trade.ReviewAfterHours > 8760 ||
		(trade.ReviewAfterHours == 0 && trade.PositionBeforeRaw != "") ||
		(trade.ReviewAfterHours > 0 && (trade.AssetMint == "" || positionErr != nil || strconv.FormatUint(position, 10) != trade.PositionBeforeRaw)) ||
		trade.Slot.IsZero() || trade.Slot != trade.Slot.Truncate(time.Minute) || !trade.ExpiresAt.After(trade.Slot) ||
		(trade.Side != "BUY" && trade.Side != "SELL") || !amountOK || trade.MaxExecutionCostBPS > 1000 ||
		!jupiter_execution.ValidID(trade.IntentID) || !jupiter_execution.ValidID(trade.ReservationID) || trade.IntentID == trade.ReservationID {
		return Trade{}, ErrStoreInvalid
	}
	return trade, nil
}

func storeTradeArgs(trade Trade) []any {
	return []any{trade.Owner, trade.Slot, trade.DecisionID, trade.IntentID, trade.ReservationID,
		trade.Side, trade.RawAmount, trade.ExpiresAt, trade.WalletSHA256, int16(trade.MaxExecutionCostBPS),
		trade.AssetMint, trade.ReviewAfterHours, trade.PositionBeforeRaw}
}

func validStoreOwner(owner string) bool {
	key, err := solana.PublicKeyFromBase58(owner)
	return err == nil && !key.IsZero() && key.String() == owner && key.IsOnCurve()
}

func validStoreSignature(value string) bool {
	signature, err := solana.SignatureFromBase58(value)
	return err == nil && signature != (solana.Signature{}) && signature.String() == value
}

func storeDatabaseError(err error) error {
	switch {
	case err == nil, errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	default:
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrStoreConflict
		}
		return ErrStoreUnavailable
	}
}
