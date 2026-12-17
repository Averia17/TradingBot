package tests

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"tradingbot/notifications/internal/notifications"
)

func startCommands(t *testing.T, bot *notifications.Telegram, analytics, research, refreshToken string) context.Context {
	t.Helper()
	return startCommandsWithReceipts(t, bot, analytics, research, refreshToken, nil)
}

func startCommandsWithReceipts(t *testing.T, bot *notifications.Telegram, analytics, research, refreshToken string, receipts *notifications.DeliveryReceipts) context.Context {
	t.Helper()
	commands, err := notifications.NewPortfolioCommands(bot, analytics, fmt.Sprint(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	if research != "" {
		if err := commands.ConfigureResearch(research); err != nil {
			t.Fatal(err)
		}
	}
	if refreshToken != "" {
		if err := commands.ConfigureResearchRefresh(refreshToken, receipts); err != nil {
			t.Fatal(err)
		}
	}
	return runCommands(t, commands)
}

func runCommands(t *testing.T, commands *notifications.PortfolioCommands) context.Context {
	t.Helper()
	ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
	done := make(chan struct{})
	go func() {
		defer close(done)
		commands.Run(ctx)
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Telegram command worker did not stop")
		}
	})
	return ctx
}

func reply(t *testing.T, ctx context.Context, stub *telegramStub) telegramMessage {
	t.Helper()
	select {
	case message := <-stub.replies:
		return message
	case <-ctx.Done():
		t.Fatalf("Telegram reply not received: %v", ctx.Err())
		return telegramMessage{}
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

func waitFor(t *testing.T, ctx context.Context, check func() bool) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for !check() {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("condition did not become true: %v", ctx.Err())
		}
	}
}

func connectKafka(t *testing.T, ctx context.Context, required bool) ([]string, *kgo.Client) {
	t.Helper()
	config := os.Getenv("TRADINGBOT_TEST_KAFKA_BROKERS")
	if config == "" {
		if required {
			t.Fatal("set TRADINGBOT_TEST_KAFKA_BROKERS to run the paper delivery rehearsal")
		}
		t.Skip("set TRADINGBOT_TEST_KAFKA_BROKERS to a disposable Kafka broker")
	}
	brokers := strings.Split(config, ",")
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	if err := client.Ping(ctx); err != nil {
		t.Fatalf("connect to Kafka: %v", err)
	}
	return brokers, client
}

func ensureTopic(t *testing.T, ctx context.Context, client *kgo.Client, topic string) {
	t.Helper()
	create := kmsg.NewPtrCreateTopicsRequest()
	create.Topics = []kmsg.CreateTopicsRequestTopic{{Topic: topic, NumPartitions: 1, ReplicationFactor: 1}}
	result, err := create.RequestWith(ctx, client)
	if err != nil || len(result.Topics) != 1 {
		t.Fatalf("create Kafka topic: %v", err)
	}
	if err := kerr.ErrorForCode(result.Topics[0].ErrorCode); err != nil && err != kerr.TopicAlreadyExists {
		t.Fatalf("create Kafka topic: %v", err)
	}
}

func startOffset(t *testing.T, ctx context.Context, client *kgo.Client, topic, group string) int64 {
	t.Helper()
	ensureTopic(t, ctx, client, topic)
	offset := endOffset(t, ctx, client, topic)
	request := kmsg.NewPtrOffsetCommitRequest()
	request.Group = group
	request.Topics = []kmsg.OffsetCommitRequestTopic{{Topic: topic, Partitions: []kmsg.OffsetCommitRequestTopicPartition{
		{Partition: 0, Offset: offset, LeaderEpoch: -1},
	}}}
	response, err := request.RequestWith(ctx, client)
	if err != nil || len(response.Topics) != 1 || len(response.Topics[0].Partitions) != 1 {
		t.Fatalf("isolate Kafka test group: %v", err)
	}
	if err := kerr.ErrorForCode(response.Topics[0].Partitions[0].ErrorCode); err != nil {
		t.Fatalf("isolate Kafka test group: %v", err)
	}
	return offset
}

func endOffset(t *testing.T, ctx context.Context, client *kgo.Client, topic string) int64 {
	t.Helper()
	request := kmsg.NewPtrListOffsetsRequest()
	request.Topics = []kmsg.ListOffsetsRequestTopic{{
		Topic: topic, Partitions: []kmsg.ListOffsetsRequestTopicPartition{{Partition: 0, Timestamp: -1, CurrentLeaderEpoch: -1}},
	}}
	var offset int64
	waitFor(t, ctx, func() bool {
		response, err := request.RequestWith(ctx, client)
		if err != nil || len(response.Topics) != 1 || len(response.Topics[0].Partitions) != 1 {
			return false
		}
		result := response.Topics[0].Partitions[0]
		offset = result.Offset
		return result.ErrorCode == 0
	})
	return offset
}

func waitForCommit(t *testing.T, ctx context.Context, client *kgo.Client, topic, group string, want int64) {
	t.Helper()
	waitFor(t, ctx, func() bool {
		offset, err := committedOffset(ctx, client, topic, group)
		return err == nil && offset == want
	})
}

func committedOffset(ctx context.Context, client *kgo.Client, topic, group string) (int64, error) {
	request := kmsg.NewPtrOffsetFetchRequest()
	request.Group = group
	request.Groups = []kmsg.OffsetFetchRequestGroup{{Group: group, MemberEpoch: -1}}
	response, err := request.RequestWith(ctx, client)
	if err != nil {
		return -1, err
	}
	if err := kerr.ErrorForCode(response.ErrorCode); err != nil && err != kerr.GroupIDNotFound {
		return -1, err
	}
	for _, item := range response.Topics {
		if item.Topic == topic && len(item.Partitions) == 1 {
			partition := item.Partitions[0]
			return partition.Offset, kerr.ErrorForCode(partition.ErrorCode)
		}
	}
	for _, result := range response.Groups {
		if result.Group != group {
			continue
		}
		if err := kerr.ErrorForCode(result.ErrorCode); err != nil && err != kerr.GroupIDNotFound {
			return -1, err
		}
		for _, item := range result.Topics {
			if item.Topic == topic && len(item.Partitions) == 1 {
				partition := item.Partitions[0]
				return partition.Offset, kerr.ErrorForCode(partition.ErrorCode)
			}
		}
	}
	return -1, nil
}

func startConsumer(t *testing.T, ctx context.Context, brokers []string, topic, group string, bot *notifications.Telegram) <-chan error {
	t.Helper()
	return startConsumerWithDatabase(t, ctx, brokers, topic, group, bot, notificationTestDatabase(t, ctx))
}

func startConsumerWithDatabase(t *testing.T, ctx context.Context, brokers []string, topic, group string, bot *notifications.Telegram, dsn string, options ...notifications.ConsumerOptions) <-chan error {
	t.Helper()
	receipts := openTestDeliveryReceipts(t, ctx, dsn, bot)
	run, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		var config notifications.ConsumerOptions
		if len(options) != 0 {
			config = options[0]
		}
		done <- bot.Consume(run, brokers, topic, group, receipts, config)
	}()
	t.Cleanup(func() {
		stop()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Error(err)
			}
		case <-time.After(7 * time.Second):
			t.Error("Kafka consumer did not stop")
		}
	})
	return done
}

func openTestDeliveryReceipts(t *testing.T, ctx context.Context, dsn string, bot *notifications.Telegram) *notifications.DeliveryReceipts {
	t.Helper()
	receipts, err := notifications.OpenDeliveryReceipts(ctx, dsn, bot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(receipts.Close)
	return receipts
}

func researchNotificationTestDatabase(t *testing.T) string {
	t.Helper()
	if os.Getenv("TRADINGBOT_TEST_DATABASE_URL") == "" {
		t.Skip("set TRADINGBOT_TEST_DATABASE_URL to test delivery from the research outbox")
	}
	return notificationTestDatabase(t, t.Context())
}

func notificationTestDatabase(t *testing.T, ctx context.Context) string {
	t.Helper()
	base := os.Getenv("TRADINGBOT_TEST_DATABASE_URL")
	if base == "" {
		t.Fatal("set TRADINGBOT_TEST_DATABASE_URL to a disposable PostgreSQL database for Kafka notification tests")
	}
	dsn, err := url.Parse(base)
	if err != nil || (dsn.Scheme != "postgresql" && dsn.Scheme != "postgres") {
		t.Fatal("expected a PostgreSQL test URI")
	}
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal("connect to test PostgreSQL")
	}
	schema := "notification_" + strings.ToLower(rand.Text())
	quoted := pgx.Identifier{schema}.Sanitize()
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer admin.Close(cleanup)
		if _, err := admin.Exec(cleanup, "DROP SCHEMA IF EXISTS "+quoted+" CASCADE"); err != nil {
			t.Errorf("drop notification test schema: %v", err)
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
