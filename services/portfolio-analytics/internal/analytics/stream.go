package analytics

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// Consume acknowledges Kafka only after the record and any resulting state
// are durable. A gap can be staged and acknowledged before its predecessor.
func Consume(ctx context.Context, store *Store, brokers []string, group, accountID string, ready func()) error {
	client, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumeTopics(AccountTopic, HeadTopic, ValuationTopic),
		kgo.ConsumerGroup(group),
		kgo.ConsumeResetOffset(kgo.NoResetOffset().AtStart()),
		kgo.FetchIsolationLevel(kgo.ReadCommitted()),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
	)
	if err != nil {
		return fmt.Errorf("configure analytics Kafka consumer: %w", err)
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		defer cancel()
		_ = client.LeaveGroupContext(shutdown)
		client.Close()
	}()
	ping, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = client.Ping(ping)
	cancel()
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("check analytics Kafka connection: %w", err)
	}
	for ctx.Err() == nil {
		if err := consumeBatch(ctx, client, store, accountID, ready); err != nil {
			return err
		}
	}
	return nil
}

func consumeBatch(ctx context.Context, client *kgo.Client, store *Store, accountID string, ready func()) error {
	// 32 records at the per-record timeout leave room for the commit within
	// the consumer's five-minute max poll interval.
	fetches := client.PollRecords(ctx, 32)
	defer client.AllowRebalance()
	if ctx.Err() != nil {
		return nil
	}
	if err := fetches.Err(); err != nil {
		return fmt.Errorf("fetch analytics record: %w", err)
	}
	records := fetches.Records()
	var applyErr error
	accepted := 0
	sawAccount := false
	for _, record := range records {
		if ctx.Err() != nil {
			break
		}
		var ownRecord bool
		ownRecord, applyErr = consumeRecord(ctx, store, accountID, record)
		if ctx.Err() != nil {
			applyErr = nil
			break
		}
		if applyErr != nil {
			break
		}
		sawAccount = sawAccount || ownRecord
		accepted++
	}
	if accepted == 0 {
		return applyErr
	}
	// CommitRecords takes the highest offset per partition. Only the durable
	// prefix is eligible, including when a later record fails or is canceled.
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := client.CommitRecords(commit, records[:accepted]...); err != nil && ctx.Err() == nil {
		return errors.Join(applyErr, fmt.Errorf("commit analytics Kafka offsets: %w", err))
	}
	if ready != nil && sawAccount && applyErr == nil && ctx.Err() == nil {
		ready()
	}
	return applyErr
}

func consumeRecord(ctx context.Context, store *Store, accountID string, record *kgo.Record) (bool, error) {
	key := string(record.Key)
	if !ValidAccountID(key) {
		return false, fmt.Errorf("invalid account key at %s[%d]@%d", record.Topic, record.Partition, record.Offset)
	}
	if key != accountID {
		return false, nil
	}
	apply, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	if err := ingest(apply, store, accountID, record.Topic, record.Value); err != nil {
		return false, fmt.Errorf("apply Kafka record %s[%d]@%d: %w", record.Topic, record.Partition, record.Offset, err)
	}
	return true, nil
}

func ingest(ctx context.Context, store *Store, accountID, topic string, value []byte) error {
	switch topic {
	case AccountTopic:
		event, err := DecodeAccount(value)
		return ingestAccountRecord(event.AccountID, accountID, err, func() error { return store.account(ctx, event) })
	case HeadTopic:
		head, err := DecodeHead(value)
		return ingestAccountRecord(head.AccountID, accountID, err, func() error { return store.head(ctx, head) })
	case ValuationTopic:
		row, err := DecodeValuation(value)
		return ingestAccountRecord(row.AccountID, accountID, err, func() error { return store.valuation(ctx, row) })
	default:
		return errors.New("unknown analytics topic")
	}
}

func ingestAccountRecord(incoming, expected string, err error, apply func() error) error {
	if err != nil {
		return err
	}
	if incoming != expected {
		return errors.New("analytics payload account differs from the Kafka key")
	}
	return apply()
}

// PublishArchive validates an entire immutable JSON array before publishing.
// On error, the count is the confirmed prefix. Other records in the failed
// batch may already be durable. Retrying the whole archive is safe because
// record IDs and payload digests are stable.
func PublishArchive(ctx context.Context, brokers []string, accountID, path string) (int, string, error) {
	const maxArchiveBytes = 16 * 1024 * 1024
	const publishBatchSize = 256
	file, err := os.Open(path)
	if err != nil {
		return 0, "", errors.New("could not open valuation archive")
	}
	defer file.Close()
	body, err := io.ReadAll(io.LimitReader(file, maxArchiveBytes+1))
	if err != nil || len(body) > maxArchiveBytes {
		return 0, "", errors.New("could not read valuation archive within size limit")
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(body, &entries); err != nil || len(entries) == 0 || len(entries) > 10_000 {
		return 0, "", errors.New("valuation archive must be an array of 1 to 10000 records")
	}
	ids := make(map[string]bool, len(entries))
	for i, data := range entries {
		row, err := DecodeValuation(data)
		if err != nil || row.AccountID != accountID || ids[row.ID] {
			return 0, "", fmt.Errorf("invalid or repeated valuation record at index %d", i)
		}
		ids[row.ID] = true
	}
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordDeliveryTimeout(20*time.Second))
	if err != nil {
		return 0, "", fmt.Errorf("configure valuation Kafka publisher: %w", err)
	}
	defer client.Close()
	key := []byte(accountID)
	count := 0
	for chunk := range slices.Chunk(entries, publishBatchSize) {
		records := make([]*kgo.Record, len(chunk))
		for i, data := range chunk {
			records[i] = &kgo.Record{Topic: ValuationTopic, Key: key, Value: data}
		}
		results := client.ProduceSync(ctx, records...)
		firstFailed := len(records)
		var firstErr error
		for _, result := range results {
			if result.Err != nil {
				// The client returns results in callback order.
				if i := slices.Index(records, result.Record); i < firstFailed {
					firstFailed, firstErr = i, result.Err
				}
			}
		}
		if firstErr != nil {
			index := count + firstFailed
			return index, "", fmt.Errorf("publish valuation record %d: %w", index, firstErr)
		}
		count += len(records)
	}
	digest := sha256.Sum256(body)
	return count, hex.EncodeToString(digest[:]), nil
}
