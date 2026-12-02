package tests

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"tradingbot/portfolio-analytics/internal/analytics"
)

type service struct {
	account string
	dsn     string
	brokers []string
	client  *kgo.Client
}

type instance struct {
	server *httptest.Server
	done   chan struct{}
	err    error
	stop   func()
}

func setupService(t *testing.T, stream bool) service {
	t.Helper()
	cfg := service{account: randomUUID(t), dsn: setupDatabase(t)}
	if !stream {
		return cfg
	}
	raw := strings.TrimSpace(os.Getenv("TRADINGBOT_TEST_KAFKA_BROKERS"))
	if raw == "" {
		t.Skip("set TRADINGBOT_TEST_KAFKA_BROKERS for Kafka integration")
	}
	cfg.brokers = strings.Split(raw, ",")
	client, err := kgo.NewClient(kgo.SeedBrokers(cfg.brokers...))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	cfg.client = client
	setupTopics(t, client)
	return cfg
}

func setupDatabase(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("TRADINGBOT_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("set TRADINGBOT_TEST_DATABASE_URL for PostgreSQL integration")
	}
	endpoint, err := url.Parse(raw)
	if err != nil || (endpoint.Scheme != "postgres" && endpoint.Scheme != "postgresql") {
		t.Fatal("invalid PostgreSQL test URL")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	connection, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal("could not connect to test PostgreSQL")
	}
	schema := "analytics_test_" + strings.ToLower(rand.Text())
	identifier := pgx.Identifier{schema}.Sanitize()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		defer connection.Close(ctx)
		if _, err := connection.Exec(ctx, "DROP SCHEMA IF EXISTS "+identifier+" CASCADE"); err != nil {
			t.Error("could not clean up analytics PostgreSQL schema")
		}
	})
	if _, err := connection.Exec(ctx, "CREATE SCHEMA "+identifier); err != nil {
		t.Fatal("could not create analytics PostgreSQL schema")
	}
	query := endpoint.Query()
	query.Set("search_path", schema)
	endpoint.RawQuery = query.Encode()
	return endpoint.String()
}

func setupTopics(t *testing.T, client *kgo.Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	request := kmsg.NewPtrCreateTopicsRequest()
	for _, name := range []string{analytics.AccountTopic, analytics.HeadTopic, analytics.ValuationTopic} {
		topic := kmsg.NewCreateTopicsRequestTopic()
		topic.Topic, topic.NumPartitions, topic.ReplicationFactor = name, 1, 1
		request.Topics = append(request.Topics, topic)
	}
	response, err := request.RequestWith(ctx, client)
	if err != nil {
		t.Fatalf("create Kafka topics: %v", err)
	}
	for _, topic := range response.Topics {
		if err := kerr.ErrorForCode(topic.ErrorCode); err != nil && err != kerr.TopicAlreadyExists {
			t.Fatalf("create Kafka topic %s: %v", topic.Topic, err)
		}
	}
}

func (cfg service) start(t *testing.T) *instance {
	t.Helper()
	openCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	store, err := analytics.Open(openCtx, cfg.dsn)
	cancel()
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	var ready atomic.Bool
	run := &instance{done: make(chan struct{})}
	if cfg.client != nil {
		go func() {
			defer close(run.done)
			run.err = analytics.Consume(ctx, store, cfg.brokers, "analytics-integration-"+cfg.account, cfg.account, func() {
				ready.Store(true)
			})
			ready.Store(false)
		}()
	} else {
		close(run.done)
	}
	policy := analytics.Policy{MarkMaxAge: 72 * time.Hour, HeadMaxAge: 2 * time.Minute, BenchmarkID: "test-total-return"}
	run.server = httptest.NewServer(analytics.HTTPHandler(store, cfg.account, policy, ready.Load))
	run.server.Client().Timeout = 5 * time.Second
	run.stop = sync.OnceFunc(func() {
		run.server.Close()
		stop()
		<-run.done
		store.Close()
	})
	t.Cleanup(run.stop)
	return run
}

func (cfg service) publish(t *testing.T, topic string, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := cfg.client.ProduceSync(ctx, &kgo.Record{Topic: topic, Key: []byte(cfg.account), Value: raw}).FirstErr(); err != nil {
		t.Fatalf("publish Kafka record to %s: %v", topic, err)
	}
}

func (cfg service) publishEvents(t *testing.T, events []analytics.AccountEvent) {
	t.Helper()
	for _, event := range events {
		cfg.publish(t, analytics.AccountTopic, event)
	}
}

func (run *instance) get(t *testing.T, path string) (int, []byte) {
	t.Helper()
	response, err := run.server.Client().Get(run.server.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, raw
}

func (run *instance) waitReport(t *testing.T, found func(analytics.Report) bool) (analytics.Report, []byte) {
	t.Helper()
	deadline := time.NewTimer(25 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(30 * time.Millisecond)
	defer ticker.Stop()
	for {
		status, raw := run.get(t, "/v1/portfolio?period=7d")
		var report analytics.Report
		if status == http.StatusOK && json.Unmarshal(raw, &report) == nil && found(report) {
			return report, raw
		}
		select {
		case <-run.done:
			t.Fatalf("analytics stream stopped before report: %v", run.err)
		case <-deadline.C:
			t.Fatalf("report never reached expected state: HTTP %d: %s", status, raw)
		case <-ticker.C:
		}
	}
}

func randomUUID(t *testing.T) string {
	t.Helper()
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	raw[6], raw[8] = (raw[6]&0x0f)|0x40, (raw[8]&0x3f)|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
}
