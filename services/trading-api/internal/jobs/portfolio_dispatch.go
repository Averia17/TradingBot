package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/goware/pgqueue"
	"github.com/jackc/pgx/v5"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"tradingbot/trading-api/internal/contract"
)

const PortfolioDispatchTopic = "tradingbot.research.portfolio.requested.v1"

type portfolioDispatch struct {
	Version   string `json:"schema_version"`
	RequestID string `json:"request_id"`
	JobID     string `json:"job_id"`
	AccountID string `json:"account_id"`
}

func validDispatchRequestID(id string) bool {
	return paperDispatchUUID.MatchString(id) && id != "00000000-0000-0000-0000-000000000000"
}

func (e portfolioDispatch) valid() bool {
	return e.Version == "1.0" && validDispatchRequestID(e.RequestID) &&
		paperDispatchUUID.MatchString(e.JobID) && paperDispatchUUID.MatchString(e.AccountID)
}

var portfolioDispatchJob = pgqueue.JobSpec[portfolioDispatch]{
	Queue:          "research_portfolio_dispatch",
	HashFn:         func(e portfolioDispatch) *string { return &e.JobID },
	PollInterval:   time.Second,
	MaxRetries:     120,
	RetryDelay:     time.Second,
	LeaseDuration:  30 * time.Second,
	FinalizeBuffer: 8 * time.Second,
}

func (s *Store) enqueuePortfolioDispatch(ctx context.Context, tx pgx.Tx, event portfolioDispatch) error {
	if _, err := tx.Exec(ctx, `INSERT INTO research_portfolio_dispatch (job_id, account_id, request_id)
		VALUES ($1, $2, $3)`, event.JobID, event.AccountID, event.RequestID); err != nil {
		return fmt.Errorf("record portfolio dispatch: %w", err)
	}
	_, err := pgqueue.EnqueueTx(ctx, s.portfolioQueue, tx, portfolioDispatchJob, event)
	return err
}

// RunPortfolioDispatch delivers PostgreSQL outbox tasks through Kafka before
// the corresponding analysis becomes visible to the lease consumer.
func (s *Store) RunPortfolioDispatch(ctx context.Context, brokers []string, topic, accountID string) {
	producer, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.RequiredAcks(kgo.AllISRAcks()))
	if err != nil {
		slog.Error("configure portfolio dispatch producer", "error", err)
		return
	}
	defer producer.Close()
	if !waitForPortfolioDispatchTopic(ctx, producer, topic) {
		return
	}
	var workers sync.WaitGroup
	workers.Go(func() {
		retryPortfolioDispatch(ctx, "publish portfolio research", func(ctx context.Context) error {
			worker := pgqueue.NewWorker(s.portfolioQueue, pgqueue.WithReapInterval(5*time.Second))
			if err := pgqueue.Register(worker, portfolioDispatchJob, portfolioPublisher{producer, topic}); err != nil {
				return err
			}
			return worker.Start(ctx)
		})
	})
	workers.Go(func() {
		retryPortfolioDispatch(ctx, "consume portfolio research", func(ctx context.Context) error {
			return s.consumePortfolioDispatch(ctx, brokers, topic, accountID)
		})
	})
	workers.Wait()
}

func waitForPortfolioDispatchTopic(ctx context.Context, client *kgo.Client, topic string) bool {
	// Delay claiming, leaving the durable outbox available while Kafka recovers.
	request := kmsg.NewPtrMetadataRequest()
	request.Topics = []kmsg.MetadataRequestTopic{{Topic: &topic}}
	warnAt := time.Now().Add(time.Minute)
	warned := false
	for ctx.Err() == nil {
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		metadata, err := request.RequestWith(probe, client)
		cancel()
		if err == nil && len(metadata.Topics) == 1 && metadata.Topics[0].ErrorCode == 0 {
			partitions := metadata.Topics[0].Partitions
			ready := len(partitions) > 0
			for _, partition := range partitions {
				ready = ready && partition.ErrorCode == 0 && partition.Leader >= 0
			}
			if ready {
				return true
			}
		}
		if !warned && ctx.Err() == nil && !time.Now().Before(warnAt) {
			slog.Warn("portfolio dispatch waiting for Kafka", "topic", topic)
			warned = true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
	return false
}

func retryPortfolioDispatch(ctx context.Context, operation string, run func(context.Context) error) {
	for ctx.Err() == nil {
		err := run(ctx)
		if ctx.Err() != nil {
			return
		}
		slog.Warn("portfolio dispatch interrupted", "operation", operation, "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

type portfolioPublisher struct {
	producer *kgo.Client
	topic    string
}

func (p portfolioPublisher) RunTask(ctx context.Context, job *pgqueue.Job[portfolioDispatch]) pgqueue.Result {
	event := job.Payload
	if !event.valid() {
		return pgqueue.Fail(errors.New("invalid queued portfolio dispatch"))
	}
	body, err := json.Marshal(event)
	if err != nil {
		return pgqueue.Fail(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	record := &kgo.Record{Topic: p.topic, Key: []byte(event.RequestID), Value: body}
	if err := p.producer.ProduceSync(ctx, record).FirstErr(); err != nil {
		return pgqueue.Retry(fmt.Errorf("publish portfolio research %s: %w", event.JobID, err))
	}
	return pgqueue.Done()
}

func (s *Store) consumePortfolioDispatch(ctx context.Context, brokers []string, topic, accountID string) error {
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumeTopics(topic),
		kgo.ConsumerGroup("tradingbot-portfolio-dispatch-v1-"+accountID+"-"+topic),
		kgo.ConsumeResetOffset(kgo.NoResetOffset().AtStart()), kgo.DisableAutoCommit(), kgo.BlockRebalanceOnPoll())
	if err != nil {
		return err
	}
	defer client.Close()
	for ctx.Err() == nil {
		if err := s.receivePortfolioDispatch(ctx, client, accountID); err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (s *Store) receivePortfolioDispatch(ctx context.Context, client *kgo.Client, accountID string) error {
	fetch := client.PollRecords(ctx, 1)
	defer client.AllowRebalance()
	if err := fetch.Err(); err != nil {
		return err
	}
	records := fetch.RecordIter()
	if records.Done() {
		return nil
	}
	record := records.Next()
	event, ok := decodePortfolioDispatch(record)
	if !ok {
		slog.Warn("invalid portfolio dispatch record", "partition", record.Partition, "offset", record.Offset)
	} else if event.AccountID == accountID {
		storeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.acceptPortfolioDispatch(storeCtx, event)
		cancel()
		if err != nil {
			return err
		}
	}
	commit, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return client.CommitRecords(commit, record)
}

func decodePortfolioDispatch(record *kgo.Record) (portfolioDispatch, bool) {
	var event portfolioDispatch
	if len(record.Value) > 1024 {
		return event, false
	}
	ok := contract.Decode(record.Value, contract.PortfolioDispatchEvent, &event) == nil &&
		string(record.Key) == event.RequestID
	return event, ok
}

func (s *Store) acceptPortfolioDispatch(ctx context.Context, event portfolioDispatch) error {
	tx, err := s.beginWrite(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	tag, err := tx.Exec(ctx, `UPDATE research_portfolio_dispatch SET received_at = clock_timestamp()
		WHERE job_id = $1 AND account_id = $2 AND request_id = $3 AND received_at IS NULL`,
		event.JobID, event.AccountID, event.RequestID)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if tag.RowsAffected() == 1 {
		slog.Info("Kafka portfolio research accepted", "job_id", event.JobID, "request_id", event.RequestID)
	}
	return nil
}
