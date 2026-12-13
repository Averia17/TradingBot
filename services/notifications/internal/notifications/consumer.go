package notifications

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"tradingbot/notifications/internal/fill_event"
)

// Consume sends one Kafka record at a time and acknowledges only confirmed deliveries.
func Consume(ctx context.Context, brokers []string, topic, group string, receipts *DeliveryReceipts, send func(context.Context, string) error) error {
	if receipts == nil {
		return errors.New("notification delivery receipts are required")
	}
	kafka, err := kgo.NewClient(
		kgo.SeedBrokers(brokers...),
		kgo.ConsumeTopics(topic),
		kgo.ConsumerGroup(group),
		kgo.ConsumeResetOffset(kgo.NoResetOffset().AtStart()),
		kgo.FetchIsolationLevel(kgo.ReadCommitted()),
		kgo.DisableAutoCommit(),
		kgo.BlockRebalanceOnPoll(),
	)
	if err != nil {
		return fmt.Errorf("configure notification consumer: %w", err)
	}
	defer func() {
		shutdown, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = kafka.LeaveGroupContext(shutdown)
		kafka.Close()
	}()

	slog.Info("polling Kafka for notifications", "topic", topic, "group", group)
	for ctx.Err() == nil {
		if err := pollAndDeliver(ctx, kafka, receipts, send); err != nil {
			return err
		}
	}
	return nil
}

func pollAndDeliver(ctx context.Context, kafka *kgo.Client, receipts *DeliveryReceipts, send func(context.Context, string) error) error {
	fetches := kafka.PollRecords(ctx, 1)
	defer kafka.AllowRebalance()
	if ctx.Err() != nil {
		return nil
	}
	if err := fetches.Err(); err != nil {
		return fmt.Errorf("fetch notification: %w", err)
	}
	records := fetches.RecordIter()
	if records.Done() {
		return nil
	}
	record := records.Next()
	if err := deliverRecord(ctx, receipts, record, send); err != nil {
		return fmt.Errorf("Kafka record %s[%d]@%d: %w", record.Topic, record.Partition, record.Offset, err)
	}

	// Finish the offset commit during shutdown after a durable receipt or rejection.
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Second)
	defer cancel()
	if err := kafka.CommitRecords(commit, record); err != nil {
		return fmt.Errorf("Kafka record %s[%d]@%d was not confirmed committed: %w",
			record.Topic, record.Partition, record.Offset, err)
	}
	return nil
}

func deliverRecord(ctx context.Context, receipts *DeliveryReceipts, record *kgo.Record, send func(context.Context, string) error) error {
	id, message, err := decodeMessage(record)
	if err != nil {
		return rejectRecord(ctx, receipts, record, "invalid_payload")
	}
	if string(record.Key) != id {
		return rejectRecord(ctx, receipts, record, "event_key_mismatch")
	}
	delivered, err := receipts.deliver(ctx, record.Topic, id, record.Value, func(ctx context.Context) error {
		return send(ctx, message)
	})
	if errors.Is(err, errDeliveryConflict) {
		return rejectRecord(ctx, receipts, record, "event_content_conflict")
	}
	if delivered {
		slog.Info("notification delivered", "event_id", id, "topic", record.Topic,
			"partition", record.Partition, "offset", record.Offset)
	}
	return err
}

func rejectRecord(ctx context.Context, receipts *DeliveryReceipts, record *kgo.Record, reason string) error {
	if err := receipts.reject(ctx, record, reason); err != nil {
		return err
	}
	slog.Warn("Kafka notification rejected", "reason", reason, "topic", record.Topic,
		"partition", record.Partition, "offset", record.Offset)
	return nil
}

func decodeMessage(record *kgo.Record) (id, message string, err error) {
	if record.Topic == AlertTopic {
		return decodeAlert(record.Value)
	}
	if record.Topic == fill_event.PaperTopic {
		event, err := fill_event.DecodePaper(record.Value)
		if err != nil {
			return "", "", fmt.Errorf("invalid paper fill event: %w", err)
		}
		return event.ID, paperMessage(event), nil
	}
	event, err := fill_event.Decode(record.Value)
	if err != nil {
		return "", "", fmt.Errorf("invalid trade event: %w", err)
	}
	return event.ID, tradeMessage(event), nil
}

func paperMessage(event fill_event.PaperEvent) string {
	side := "Покупка"
	if event.Side == "SELL" {
		side = "Продажа"
	}
	quantity := decimalQuantity(event.QuantityRaw, event.Decimals)
	return fmt.Sprintf("[PAPER · СИМУЛЯЦИЯ] %s %s\nКоличество: %s\nВаловая сумма: %s USD\nКомиссия: %s USD\nИсполнено: %s\nID исполнения: %s",
		side, event.InstrumentID, quantity, event.GrossUSD, event.FeeUSD, event.FilledAt.Format(time.RFC3339Nano), event.ID)
}

func tradeMessage(event fill_event.Event) string {
	mode := strings.ToUpper(event.Mode)
	side := "Покупка"
	if event.Side == "SELL" {
		side = "Продажа"
	}
	return fmt.Sprintf("[%s] %s %s\nКоличество: %s\nЦена: %s %s\nИсполнено: %s\nID исполнения: %s",
		mode, side, event.InstrumentID, event.Quantity,
		event.Price, event.Currency, event.FilledAt.UTC().Format(time.RFC3339Nano), event.ID)
}
