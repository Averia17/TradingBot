package notifications

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"net"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kgo"
)

//go:embed 001_delivery_receipts.sql
var deliveryReceiptsSQL string

//go:embed 002_telegram_chat_messages.sql
var telegramChatMessagesSQL string

type DeliveryReceipts struct {
	pool        *pgxpool.Pool
	destination string
}

func OpenDeliveryReceipts(ctx context.Context, dsn string, telegram *Telegram) (*DeliveryReceipts, error) {
	if dsn == "" {
		return nil, errors.New("TRADINGBOT_NOTIFICATION_DATABASE_URL is required")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("invalid notification database configuration")
	}
	config.MaxConns = 4
	config.ConnConfig.ConnectTimeout = 5 * time.Second
	config.ConnConfig.RuntimeParams["synchronous_commit"] = "on"
	config.ConnConfig.RuntimeParams["statement_timeout"] = "5000"
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		return nil, errors.New("initialize notification database pool")
	}
	if err := migrateDeliveryReceipts(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return &DeliveryReceipts{pool: pool, destination: telegram.destination()}, nil
}

func (r *DeliveryReceipts) Close() { r.pool.Close() }

func beginReceiptMigration(ctx context.Context, pool *pgxpool.Pool) (pgx.Tx, error) {
	for {
		tx, err := pool.Begin(ctx)
		if err == nil {
			return tx, nil
		}
		var server *pgconn.PgError
		var network net.Error
		if errors.As(err, &server) {
			if server.Code != "57P03" && server.Code != "57P01" {
				return nil, errors.New("notification database rejected the startup connection")
			}
		} else if !errors.As(err, &network) && !pgconn.Timeout(err) {
			return nil, errors.New("notification database startup connection failed")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func migrateDeliveryReceipts(ctx context.Context, pool *pgxpool.Pool) error {
	connect, cancel := context.WithTimeout(ctx, time.Minute)
	tx, err := beginReceiptMigration(connect, pool)
	cancel()
	if err != nil {
		return err
	}
	ctx, cancelMigration := context.WithTimeout(ctx, 10*time.Second)
	defer cancelMigration()
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = tx.Rollback(cleanup)
	}()
	var fsync string
	if err := tx.QueryRow(ctx, "SHOW fsync").Scan(&fsync); err != nil || fsync != "on" {
		return errors.New("notification receipt durability requires PostgreSQL fsync enabled")
	}
	const migrationLock int64 = 79077101940501202
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationLock); err != nil {
		return errors.New("lock notification receipt migration")
	}
	if _, err := tx.Exec(ctx, deliveryReceiptsSQL); err != nil {
		return errors.New("migrate notification receipts")
	}
	if _, err := tx.Exec(ctx, telegramChatMessagesSQL); err != nil {
		return errors.New("migrate Telegram chat messages")
	}
	if err := tx.Commit(ctx); err != nil {
		return errors.New("commit notification receipt migration")
	}
	return nil
}

var errDeliveryConflict = errors.New("notification event ID already exists with different contents")

func (r *DeliveryReceipts) deliver(ctx context.Context, stream, id string, payload []byte, send func(context.Context) error) (bool, error) {
	attempt, err := r.claim(ctx, stream, id, payload)
	if err != nil || attempt == "" {
		return false, err
	}
	// Leave time to write the receipt before the 45-second delivery lease expires.
	sendCtx, cancel := context.WithTimeout(ctx, 32*time.Second)
	err = send(sendCtx)
	cancel()
	if err != nil {
		return false, fmt.Errorf("send event %s: %w", id, err)
	}
	if err := r.confirm(ctx, stream, id, attempt); err != nil {
		return false, fmt.Errorf("Telegram accepted event %s: %w", id, err)
	}
	return true, nil
}

// claim returns an empty attempt for a previously confirmed delivery.
func (r *DeliveryReceipts) claim(ctx context.Context, topic, id string, payload []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	digest := sha256.Sum256(payload)
	attempt := rand.Text()
	tag, err := r.pool.Exec(ctx, `INSERT INTO notification_delivery_receipts AS receipt
		(destination, topic, event_id, payload_sha256, attempt, lease_until)
		VALUES ($1, $2, $3, $4, $5, clock_timestamp() + interval '45 seconds')
		ON CONFLICT (destination, topic, event_id) DO UPDATE
		SET attempt = EXCLUDED.attempt, lease_until = clock_timestamp() + interval '45 seconds'
		WHERE receipt.payload_sha256 = EXCLUDED.payload_sha256 AND receipt.delivered_at IS NULL
		AND receipt.lease_until <= clock_timestamp()`, r.destination, topic, id, digest[:], attempt)
	if err != nil {
		return "", errors.New("reserve notification delivery")
	}
	if tag.RowsAffected() == 1 {
		return attempt, nil
	}
	var same, delivered bool
	err = r.pool.QueryRow(ctx, `SELECT payload_sha256 = $4, delivered_at IS NOT NULL
		FROM notification_delivery_receipts WHERE destination = $1 AND topic = $2 AND event_id = $3`,
		r.destination, topic, id, digest[:]).Scan(&same, &delivered)
	if err != nil {
		return "", errors.New("read notification receipt")
	}
	if !same {
		return "", errDeliveryConflict
	}
	if !delivered {
		return "", errors.New("notification delivery lease is still active")
	}
	return "", nil
}

func (r *DeliveryReceipts) confirm(ctx context.Context, topic, id, attempt string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	tag, err := r.pool.Exec(ctx, `UPDATE notification_delivery_receipts SET delivered_at = clock_timestamp()
		WHERE destination = $1 AND topic = $2 AND event_id = $3 AND attempt = $4 AND delivered_at IS NULL`,
		r.destination, topic, id, attempt)
	if err != nil || tag.RowsAffected() != 1 {
		return errors.New("persist Telegram delivery receipt")
	}
	return nil
}

func (r *DeliveryReceipts) reject(ctx context.Context, record *kgo.Record, reason string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	digest := sha256.Sum256(record.Value)
	_, err := r.pool.Exec(ctx, `INSERT INTO notification_rejected_records
		(destination, topic, kafka_partition, kafka_offset, reason, payload_sha256)
		VALUES ($1, $2, $3, $4, $5, $6) ON CONFLICT DO NOTHING`,
		r.destination, record.Topic, record.Partition, record.Offset, reason, digest[:])
	if err != nil {
		return errors.New("persist rejected Kafka notification")
	}
	return nil
}
