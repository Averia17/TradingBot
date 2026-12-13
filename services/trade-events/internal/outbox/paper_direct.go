package outbox

import (
	"context"
	"encoding/json"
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
	var pendingAck string
	return pollPaperOutbox(ctx, "paper fill", func(ctx context.Context) (bool, error) {
		if pendingAck == "" {
			path, err := publishOnePaperFill(ctx, producer, source)
			if err != nil || path == "" {
				return false, err
			}
			pendingAck = path
		}
		// Keep the Kafka ACK across retries of the idempotent Accounts request.
		if err := source.ack(ctx, pendingAck); err != nil {
			return false, err
		}
		pendingAck = ""
		return true, nil
	})
}

func publishOnePaperFill(ctx context.Context, producer *kgo.Client, source *PaperSource) (string, error) {
	event, payload, err := nextPaperFill(ctx, source)
	if err != nil || event == nil {
		return "", err
	}
	record := &kgo.Record{Topic: fill_event.PaperTopic, Key: []byte(event.ID), Value: payload}
	publishCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	err = producer.ProduceSync(publishCtx, record).FirstErr()
	cancel()
	if err != nil {
		return "", fmt.Errorf("%w: fill %s: %w", errPaperKafkaUnavailable, event.ID, err)
	}
	slog.Info("fill event acknowledged by Kafka", "event_id", event.ID,
		"topic", record.Topic, "partition", record.Partition, "offset", record.Offset)
	return paperFillPath(event), nil
}

func nextPaperFill(ctx context.Context, source *PaperSource) (*fill_event.PaperEvent, []byte, error) {
	entry, err := source.next(ctx, "fills")
	if err != nil || entry == nil {
		return nil, nil, err
	}
	event, err := fill_event.DecodePaper(entry.Payload)
	if err != nil || entry.AccountVersion != 0 || event.AccountID != entry.AccountID || event.FillEventID != entry.EventID {
		return nil, nil, errors.New("invalid account outbox fill identity")
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return nil, nil, fmt.Errorf("encode paper fill: %w", err)
	}
	return &event, payload, nil
}

func paperFillPath(event *fill_event.PaperEvent) string {
	return "/fills/" + event.AccountID + "/" + event.FillEventID
}
