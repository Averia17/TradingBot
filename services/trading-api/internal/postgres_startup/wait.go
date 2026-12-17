package postgres_startup

import (
	"context"
	"errors"
	"net"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Wait checks the real application connection before running migrations.
func Wait(ctx context.Context, pool *pgxpool.Pool) error {
	for {
		err := pool.Ping(ctx)
		if err == nil {
			return nil
		}
		var server *pgconn.PgError
		var network net.Error
		if errors.As(err, &server) {
			if server.Code != "57P03" && server.Code != "57P01" {
				return errors.New("PostgreSQL rejected the startup connection")
			}
		} else if !errors.As(err, &network) && !pgconn.Timeout(err) {
			return errors.New("PostgreSQL startup connection failed")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}
