// Package jupiter_phantom records the sequence of an owner-operated canary.
package jupiter_phantom

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/solana_balance"
)

var (
	ErrInvalid     = errors.New("invalid Jupiter canary request")
	ErrNotFound    = errors.New("Jupiter canary run not found")
	ErrConflict    = errors.New("Jupiter canary already active or identity, state or payload changed")
	ErrUnavailable = errors.New("Jupiter canary PostgreSQL store unavailable")
)

type Stage string

const (
	StageStarted        Stage = "started"
	StageBuyPrepared    Stage = "buy_prepared"
	StageBuySigned      Stage = "buy_signed"
	StageBuySubmitting  Stage = "buy_submitting"
	StageBuySettled     Stage = "buy_settled"
	StageSellPrepared   Stage = "sell_prepared"
	StageSellSigned     Stage = "sell_signed"
	StageSellSubmitting Stage = "sell_submitting"
	StageComplete       Stage = "complete"
	StageFailed         Stage = "failed"
)

type RunIDs struct {
	RunID             string `json:"run_id"`
	Owner             string `json:"owner"`
	BuyIntentID       string `json:"buy_intent_id"`
	BuyReservationID  string `json:"buy_reservation_id"`
	SellIntentID      string `json:"sell_intent_id"`
	SellReservationID string `json:"sell_reservation_id"`
}

type Run struct {
	IDs      RunIDs                           `json:"ids"`
	Stage    Stage                            `json:"stage"`
	Prepared *jupiter.PreparedSwap            `json:"prepared,omitempty"`
	Signed   *jupiter_execution.Request       `json:"signed,omitempty"`
	Buy      *solana_balance.Settlement       `json:"buy,omitempty"`
	Sell     *solana_balance.Settlement       `json:"sell,omitempty"`
	Failure  *solana_balance.FailedSettlement `json:"failure,omitempty"`
}

type runPayload struct {
	Prepared *jupiter.PreparedSwap            `json:"prepared,omitempty"`
	Signed   *jupiter_execution.Request       `json:"signed,omitempty"`
	Buy      *solana_balance.Settlement       `json:"buy,omitempty"`
	Sell     *solana_balance.Settlement       `json:"sell,omitempty"`
	Failure  *solana_balance.FailedSettlement `json:"failure,omitempty"`
}

// Postgres belongs to the account writer and is bound to one configured owner.
type Postgres struct {
	pool  *pgxpool.Pool
	owner string
}

const selectRun = `SELECT r.run_id::text, r.owner, buy.intent_id::text, buy.reservation_id::text,
	sell.intent_id::text, sell.reservation_id::text, r.stage, r.payload
	FROM jupiter_phantom_canary_runs r
	JOIN jupiter_phantom_canary_legs buy ON buy.run_id = r.run_id AND buy.side = 'buy'
	JOIN jupiter_phantom_canary_legs sell ON sell.run_id = r.run_id AND sell.side = 'sell'`

// OpenPostgres opens a store with 001_canary_runs.sql applied.
func OpenPostgres(ctx context.Context, databaseURL, owner string) (*Postgres, error) {
	key, err := solana.PublicKeyFromBase58(owner)
	if err != nil || key.IsZero() || key.String() != owner || !key.IsOnCurve() || databaseURL == "" {
		return nil, ErrInvalid
	}
	config, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, ErrInvalid
	}
	config.MaxConns = 4
	config.ConnConfig.RuntimeParams["synchronous_commit"] = "on"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, ErrUnavailable
	}
	if _, err := pool.Exec(ctx, selectRun+" LIMIT 0"); err != nil {
		pool.Close()
		return nil, ErrUnavailable
	}
	return &Postgres{pool: pool, owner: owner}, nil
}

func (store *Postgres) Close() { store.pool.Close() }

// Start atomically pins both legs. Repeating the exact run ID and leg IDs
// recovers the existing run. A different run cannot start for an active owner.
func (store *Postgres) Start(ctx context.Context, ids RunIDs) (Run, error) {
	if ids.Owner != store.owner || !validRunIDs(ids) {
		return Run{}, ErrInvalid
	}
	return store.transact(ctx, func(tx pgx.Tx) (Run, error) {
		inserted, err := tx.Exec(ctx, `INSERT INTO jupiter_phantom_canary_runs (run_id, owner)
			VALUES ($1, $2) ON CONFLICT DO NOTHING`, ids.RunID, ids.Owner)
		if err != nil {
			return Run{}, databaseError(err)
		}
		if inserted.RowsAffected() == 0 {
			run, err := scanRun(tx.QueryRow(ctx, selectRun+" WHERE r.run_id=$1 AND r.owner=$2", ids.RunID, ids.Owner))
			if errors.Is(err, ErrNotFound) || (err == nil && run.IDs != ids) {
				return Run{}, ErrConflict
			}
			return run, err
		}
		_, err = tx.Exec(ctx, `INSERT INTO jupiter_phantom_canary_legs (run_id, side, intent_id, reservation_id)
			VALUES ($1, 'buy', $2, $3), ($1, 'sell', $4, $5)`, ids.RunID, ids.BuyIntentID, ids.BuyReservationID, ids.SellIntentID, ids.SellReservationID)
		if err != nil {
			return Run{}, databaseError(err)
		}
		return Run{IDs: ids, Stage: StageStarted}, nil
	})
}

func (store *Postgres) Get(ctx context.Context, runID string) (Run, error) {
	if !jupiter_execution.ValidID(runID) {
		return Run{}, ErrInvalid
	}
	return scanRun(store.pool.QueryRow(ctx, selectRun+" WHERE r.run_id=$1 AND r.owner=$2", runID, store.owner))
}

func scanRun(row pgx.Row) (Run, error) {
	var run Run
	var payload []byte
	err := row.Scan(&run.IDs.RunID, &run.IDs.Owner, &run.IDs.BuyIntentID, &run.IDs.BuyReservationID,
		&run.IDs.SellIntentID, &run.IDs.SellReservationID, &run.Stage, &payload)
	if errors.Is(err, pgx.ErrNoRows) {
		return Run{}, ErrNotFound
	}
	var decoded runPayload
	if err != nil || json.Unmarshal(payload, &decoded) != nil {
		return Run{}, ErrUnavailable
	}
	run.Prepared, run.Signed, run.Buy, run.Sell, run.Failure = decoded.Prepared, decoded.Signed, decoded.Buy, decoded.Sell, decoded.Failure
	return run, nil
}

func validRunIDs(ids RunIDs) bool {
	seen := make(map[string]bool, 5)
	for _, id := range []string{ids.RunID, ids.BuyIntentID, ids.BuyReservationID, ids.SellIntentID, ids.SellReservationID} {
		if !jupiter_execution.ValidID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func (store *Postgres) transact(ctx context.Context, apply func(pgx.Tx) (Run, error)) (Run, error) {
	tx, err := store.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return Run{}, ErrUnavailable
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	run, err := apply(tx)
	if err != nil {
		return Run{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Run{}, databaseError(err)
	}
	return run, nil
}

func databaseError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrConflict
	}
	return ErrUnavailable
}
