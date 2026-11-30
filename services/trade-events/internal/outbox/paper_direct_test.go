package outbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"tradingbot/trade-events/internal/fill_event"
)

func TestDirectPaperRelayPreservesFillAcrossKafkaAndAccountsFailures(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var entry paperOutboxEntry
	data, err := os.ReadFile("../../../../contracts/valid-paper-outbox-fill.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatal(err)
	}
	fill, err := fill_event.DecodePaper(entry.Payload)
	if err != nil {
		t.Fatal(err)
	}
	wantPayload, err := json.Marshal(fill)
	if err != nil {
		t.Fatal(err)
	}
	var acknowledgements atomic.Int32
	source := testPaperSource(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET " + paperOutboxPath + "/fills/next":
			if acknowledgements.Load() == 2 {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if err := json.NewEncoder(w).Encode(entry); err != nil {
				t.Error(err)
			}
		case "POST " + paperOutboxPath + "/fills/" + entry.AccountID + "/" + entry.EventID + "/ack":
			if acknowledgements.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	const topic = fill_event.PaperTopic
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, topic))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Produce}, Err: kerr.PolicyViolation, Count: 1})
	producer := kafkaClient(t, kgo.SeedBrokers(cluster.ListenAddrs()...), kgo.RequiredAcks(kgo.AllISRAcks()))
	if published, err := publishOnePaperFill(ctx, producer, source); published || !errors.Is(err, kerr.PolicyViolation) {
		t.Fatalf("failed Kafka publication reported as complete: %t, %v", published, err)
	}
	if acknowledgements.Load() != 0 {
		t.Fatal("Accounts acknowledged a fill Kafka rejected")
	}
	if published, err := publishOnePaperFill(ctx, producer, source); published || !errors.Is(err, errPaperSourceUnavailable) {
		t.Fatalf("failed Accounts acknowledgement reported as complete: %t, %v", published, err)
	}
	if published, err := publishOnePaperFill(ctx, producer, source); !published || err != nil {
		t.Fatalf("paper fill did not recover: %t, %v", published, err)
	}
	if published, err := publishOnePaperFill(ctx, producer, source); published || err != nil {
		t.Fatalf("acknowledged fill was published again: %t, %v", published, err)
	}

	consumer := kafkaClient(t, kgo.SeedBrokers(cluster.ListenAddrs()...), kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{
		topic: {0: kgo.NewOffset().AtStart()},
	}))
	for i := 0; i < 2; i++ {
		fetches := consumer.PollRecords(ctx, 1)
		if err := fetches.Err(); err != nil {
			t.Fatal(err)
		}
		records := fetches.Records()
		if len(records) != 1 || string(records[0].Key) != fill.ID || !bytes.Equal(records[0].Value, wantPayload) {
			t.Fatalf("publication %d changed the committed fill key or payload", i+1)
		}
	}
}
