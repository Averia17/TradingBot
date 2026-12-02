package tests

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goware/pgqueue"
	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"tradingbot/trade-events/internal/outbox"
)

type relayService struct {
	ctx      context.Context
	brokers  []string
	producer *kgo.Client
}

func setup(t *testing.T) relayService {
	t.Helper()
	config := os.Getenv("TRADINGBOT_TEST_KAFKA_BROKERS")
	if config == "" {
		t.Skip("set TRADINGBOT_TEST_KAFKA_BROKERS to a disposable Kafka broker")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	t.Cleanup(cancel)
	brokers := strings.Split(config, ",")
	producer := kafkaClient(t, brokers, kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordDeliveryTimeout(10*time.Second))
	if err := producer.Ping(ctx); err != nil {
		t.Fatalf("connect to test Kafka: %v", err)
	}
	return relayService{ctx: ctx, brokers: brokers, producer: producer}
}

func testDatabase(t *testing.T, ctx context.Context) string {
	t.Helper()
	base := os.Getenv("TRADINGBOT_TEST_DATABASE_URL")
	if base == "" {
		t.Skip("set TRADINGBOT_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	dsn, err := url.Parse(base)
	if err != nil || (dsn.Scheme != "postgresql" && dsn.Scheme != "postgres") {
		t.Fatal("expected a PostgreSQL test URI")
	}
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal("connect to test PostgreSQL")
	}
	schema := "trade_" + strings.ToLower(rand.Text())
	quoted := pgx.Identifier{schema}.Sanitize()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer admin.Close(cleanup)
		if _, err := admin.Exec(cleanup, "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
			t.Errorf("drop test schema: %v", err)
		}
	})
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		t.Fatal(err)
	}
	query := dsn.Query()
	query.Set("search_path", schema)
	dsn.RawQuery = query.Encode()
	return dsn.String()
}

func (s relayService) openQueue(t *testing.T, dsn string) *outbox.Outbox {
	t.Helper()
	queue, err := outbox.Open(s.ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(queue.Close)
	return queue
}

func (s relayService) waitForCompletedTask(t *testing.T, dsn string) {
	t.Helper()
	db, err := pgx.Connect(s.ctx, dsn)
	if err != nil {
		t.Fatal("connect to isolated queue for completion assertion")
	}
	defer db.Close(context.Background())
	var count int
	waitFor(t, s.ctx, func() bool {
		err := db.QueryRow(s.ctx, "SELECT count(*) FROM pgqueue_tasks WHERE status = $1", pgqueue.TaskStatusCompleted).Scan(&count)
		if err != nil {
			t.Fatalf("read queue completion status: %v", err)
		}
		return count == 1
	})
}

func (s relayService) start(t *testing.T, run func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
		case <-time.After(12 * time.Second):
			t.Error("trade relay did not stop after cancellation")
		}
	})
}

func kafkaClient(t *testing.T, brokers []string, options ...kgo.Opt) *kgo.Client {
	t.Helper()
	client, err := kgo.NewClient(append([]kgo.Opt{kgo.SeedBrokers(brokers...)}, options...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	return client
}

func (s relayService) consumeNew(t *testing.T, topics ...string) *kgo.Client {
	t.Helper()
	create := kmsg.NewPtrCreateTopicsRequest()
	for _, topic := range topics {
		create.Topics = append(create.Topics, kmsg.CreateTopicsRequestTopic{
			Topic: topic, NumPartitions: 1, ReplicationFactor: 1,
		})
	}
	created, err := create.RequestWith(s.ctx, s.producer)
	if err != nil || len(created.Topics) != len(topics) {
		t.Fatalf("create test topics: %v", err)
	}
	positions := make(map[string]map[int32]kgo.Offset, len(topics))
	for _, result := range created.Topics {
		if code := kerr.ErrorForCode(result.ErrorCode); code != nil && code != kerr.TopicAlreadyExists {
			t.Fatalf("create topic %s: %v", result.Topic, code)
		}
		positions[result.Topic] = map[int32]kgo.Offset{0: kgo.NewOffset().At(s.end(t, result.Topic))}
	}
	return kafkaClient(t, s.brokers, kgo.ConsumePartitions(positions))
}

func (s relayService) end(t *testing.T, topic string) int64 {
	t.Helper()
	request := kmsg.NewPtrListOffsetsRequest()
	request.Topics = []kmsg.ListOffsetsRequestTopic{{
		Topic: topic, Partitions: []kmsg.ListOffsetsRequestTopicPartition{{Partition: 0, Timestamp: -1, CurrentLeaderEpoch: -1}},
	}}
	for {
		response, err := request.RequestWith(s.ctx, s.producer)
		if err == nil && len(response.Topics) == 1 && len(response.Topics[0].Partitions) == 1 {
			partition := response.Topics[0].Partitions[0]
			err = kerr.ErrorForCode(partition.ErrorCode)
			if err == nil {
				return partition.Offset
			}
		}
		switch err {
		case nil, kerr.UnknownTopicOrPartition, kerr.LeaderNotAvailable, kerr.NotLeaderForPartition:
		default:
			t.Fatalf("list offsets for %s: %v", topic, err)
		}
		select {
		case <-s.ctx.Done():
			t.Fatalf("Kafka topic %s not ready: %v", topic, s.ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (s relayService) record(t *testing.T, client *kgo.Client) *kgo.Record {
	t.Helper()
	for {
		fetch := client.PollRecords(s.ctx, 1)
		if err := fetch.Err(); err != nil {
			t.Fatal(err)
		}
		records := fetch.RecordIter()
		if !records.Done() {
			return records.Next()
		}
	}
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("testdata", name+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func decode[T any](t *testing.T, body []byte) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	return result
}
