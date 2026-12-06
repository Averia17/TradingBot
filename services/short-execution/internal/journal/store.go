package journal

import (
	"context"
	_ "embed"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed 001_attempts.sql
var initialSchema string

//go:embed 002_venue_orders.sql
var venueOrdersSchema string

type Store struct {
	pool *pgxpool.Pool
}

// Open connects to the dedicated short execution database and applies migrations.
func Open(ctx context.Context, dsn string) (*Store, error) {
	if dsn == "" {
		return nil, errors.New("short execution PostgreSQL configuration required")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid short execution PostgreSQL configuration")
	}
	config.MaxConns = min(config.MaxConns, 4)
	if config.MinConns > config.MaxConns || config.MinIdleConns > config.MaxConns {
		return nil, errors.New("invalid short execution PostgreSQL pool size")
	}
	if config.ConnConfig.ConnectTimeout <= 0 || config.ConnConfig.ConnectTimeout > 5*time.Second {
		config.ConnConfig.ConnectTimeout = 5 * time.Second
	}
	config.ConnConfig.RuntimeParams["synchronous_commit"] = "on"
	config.ConnConfig.RuntimeParams["lock_timeout"] = "5000"
	config.ConnConfig.RuntimeParams["statement_timeout"] = "10000"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, errors.New("configure short execution PostgreSQL pool")
	}
	store := &Store{pool: pool}
	if err := store.migrate(ctx); err != nil {
		store.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) Close() { s.pool.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.pool.Ping(ctx) }

func (s *Store) migrate(ctx context.Context) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return errors.New("connect to short execution PostgreSQL")
	}
	defer rollback(tx)
	var durability string
	if err := tx.QueryRow(ctx, `SHOW fsync`).Scan(&durability); err != nil || durability != "on" {
		return errors.New("short execution requires PostgreSQL fsync")
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(737291, 18)`); err != nil {
		return errors.New("lock short execution migration")
	}
	if _, err := tx.Exec(ctx, `CREATE TABLE IF NOT EXISTS short_execution_schema_migrations (
		version integer PRIMARY KEY, applied_at timestamptz NOT NULL DEFAULT clock_timestamp()
	)`); err != nil {
		return errors.New("create short execution migration history")
	}
	var version int
	if err := tx.QueryRow(ctx, `SELECT coalesce(max(version), 0) FROM short_execution_schema_migrations`).Scan(&version); err != nil {
		return errors.New("read short execution schema version")
	}
	migrations := []string{initialSchema, venueOrdersSchema}
	if version < 0 || version > len(migrations) {
		return errors.New("unsupported short execution schema version")
	}
	for index, migration := range migrations[version:] {
		if _, err := tx.Exec(ctx, migration, pgx.QueryExecModeSimpleProtocol); err != nil {
			return errors.New("apply short execution journal migration")
		}
		if _, err := tx.Exec(ctx, `INSERT INTO short_execution_schema_migrations (version) VALUES ($1)`,
			version+index+1); err != nil {
			return errors.New("record short execution journal migration")
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return errors.New("commit short execution journal migration")
	}
	return nil
}

func rollback(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = tx.Rollback(ctx)
}
