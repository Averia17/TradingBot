package outbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"tradingbot/trade-events/internal/fill_event"
)

var errPaperKafkaUnavailable = errors.New("paper fill not acknowledged by Kafka")

// RelayPaperFillsDirect transfers committed fills to Kafka and acknowledges
// Accounts after publication. An existing pgqueue must be drained before use.
func RelayPaperFillsDirect(ctx context.Context, producer *kgo.Client, source *PaperSource) error {
	return pollPaperOutbox(ctx, "paper fill", func(ctx context.Context) (bool, error) {
		return publishOnePaperFill(ctx, producer, source)
	})
}

func publishOnePaperFill(ctx context.Context, producer *kgo.Client, source *PaperSource) (bool, error) {
	event, payload, err := nextPaperFill(ctx, source)
	if err != nil || event == nil {
		return false, err
	}
	record := &kgo.Record{Topic: fill_event.PaperTopic, Key: []byte(event.ID), Value: payload}
	publishCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	err = producer.ProduceSync(publishCtx, record).FirstErr()
	cancel()
	if err != nil {
		return false, fmt.Errorf("%w: fill %s: %w", errPaperKafkaUnavailable, event.ID, err)
	}
	slog.Info("fill event acknowledged by Kafka", "event_id", event.ID,
		"topic", record.Topic, "partition", record.Partition, "offset", record.Offset)
	// An unconfirmed ACK can lead to redelivery with the same key and payload.
	if err := source.ack(ctx, paperFillPath(event)); err != nil {
		return false, err
	}
	return true, nil
}
