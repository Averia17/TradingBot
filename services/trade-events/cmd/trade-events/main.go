package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"tradingbot/trade-events/internal/fill_event"
	"tradingbot/trade-events/internal/kafka"
	"tradingbot/trade-events/internal/outbox"
)

func main() {
	requeue := flag.Int64("requeue-task", 0, "requeue a failed trade outbox task by ID and exit")
	paperLedger := flag.Bool("paper-ledger", false, "relay authoritative virtual paper fills from Accounts")
	paperLedgerDirect := flag.Bool("paper-ledger-direct", false, "publish paper fills from Accounts directly to Kafka after draining any queued paper fills")
	paperAccount := flag.Bool("paper-account", false, "relay authoritative paper account events and publish account heads")
	replayAccount := flag.String("replay-paper-account", "", "republish the retained source events of one paper account and exit")
	alertListen := flag.String("alerts-listen", "", "listen for operational alerts and relay their outbox to Kafka")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if *alertListen == "" {
		err = run(ctx, *requeue, *paperLedger, *paperLedgerDirect, *paperAccount, *replayAccount)
	} else if *requeue != 0 || *paperLedger || *paperLedgerDirect || *paperAccount || *replayAccount != "" {
		err = errors.New("operations outbox and trade relay modes are mutually exclusive")
	} else {
		err = runAlerts(ctx, *alertListen)
	}
	if err != nil && ctx.Err() == nil {
		slog.Error("trade events stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, requeue int64, paperLedger, paperLedgerDirect, paperAccount bool, replayAccount string) error {
	dsn := os.Getenv("TRADINGBOT_DATABASE_URL")
	fillMode := paperLedger || paperLedgerDirect
	accountMode := paperAccount || replayAccount != ""
	if !fillMode && !accountMode && requeue == 0 {
		return errors.New("specify an Accounts relay or maintenance mode")
	}
	if accountMode && (fillMode || requeue != 0 || paperAccount && replayAccount != "") ||
		paperLedgerDirect && (paperLedger || requeue != 0) {
		return errors.New("trade-events relay and maintenance modes are mutually exclusive")
	}
	if paperLedgerDirect && dsn != "" {
		return errors.New("-paper-ledger-direct requires an unset TRADINGBOT_DATABASE_URL; drain queued paper fills before switching")
	}
	if dsn == "" && !paperLedgerDirect && replayAccount == "" {
		return errors.New("TRADINGBOT_DATABASE_URL is required")
	}
	if requeue != 0 {
		if requeue < 0 {
			return errors.New("-requeue-task must be a positive task ID")
		}
		return requeueTask(ctx, dsn, requeue)
	}
	kafkaConfig, err := kafka.ReadConfig()
	if err != nil {
		return err
	}
	if fillMode && kafkaConfig.Topic != fill_event.PaperTopic {
		return errors.New("paper fill relay requires the dedicated paper topic")
	}
	if accountMode && kafkaConfig.Topic != outbox.PaperAccountTopic {
		return errors.New("paper account relay and replay require the dedicated portfolio account topic")
	}
	headInterval := 20 * time.Second
	if value := os.Getenv("TRADINGBOT_PAPER_ACCOUNT_HEAD_INTERVAL"); paperAccount && value != "" {
		headInterval, err = time.ParseDuration(value)
		if err != nil || headInterval <= 0 {
			return errors.New("TRADINGBOT_PAPER_ACCOUNT_HEAD_INTERVAL must contain a positive duration")
		}
	}
	paperSource, err := loadPaperSource()
	if err != nil {
		return err
	}
	defer paperSource.Close()
	producer, err := kgo.NewClient(kgo.SeedBrokers(kafkaConfig.Brokers...), kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordDeliveryTimeout(10*time.Second))
	if err != nil {
		return errors.New("invalid Kafka producer configuration")
	}
	defer producer.Close()
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := producer.Ping(startup); err != nil {
		return errors.New("Kafka unreachable at startup")
	}
	if replayAccount != "" {
		count, err := outbox.ReplayPaperAccount(ctx, producer, paperSource, replayAccount)
		if err != nil {
			return err
		}
		slog.Info("paper account replay published", "account_id", replayAccount, "events", count)
		return nil
	}
	if paperLedgerDirect {
		cancel()
		stopHealth := startRelayHealth(nil, producer, kafkaConfig.Topic, paperSource)
		defer stopHealth()
		slog.Info("direct paper fill relay started", "topic", kafkaConfig.Topic)
		return outbox.RelayPaperFillsDirect(ctx, producer, paperSource)
	}
	queue, err := outbox.Open(startup, dsn)
	if err != nil {
		return err
	}
	defer queue.Close()
	stopHealth := startRelayHealth(queue, producer, kafkaConfig.Topic, paperSource)
	defer stopHealth()
	slog.Info("trade relay started", "topic", kafkaConfig.Topic)
	if paperAccount {
		return queue.RelayPaperAccounts(ctx, producer, paperSource, headInterval)
	}
	return queue.RelayPaper(ctx, producer, paperSource)
}

func loadPaperSource() (*outbox.PaperSource, error) {
	token := os.Getenv("TRADINGBOT_ACCOUNTS_OUTBOX_TOKEN")
	if path := os.Getenv("TRADINGBOT_ACCOUNTS_OUTBOX_TOKEN_FILE"); path != "" {
		if token != "" {
			return nil, errors.New("configure the Accounts outbox token with either the value or a file")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, errors.New("cannot read the Accounts outbox token file")
		}
		token = strings.TrimSpace(string(raw))
	}
	return outbox.NewPaperSource(os.Getenv("TRADINGBOT_ACCOUNTS_URL"), token)
}

func requeueTask(ctx context.Context, dsn string, id int64) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	queue, err := outbox.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer queue.Close()
	if err := queue.Requeue(ctx, id); err != nil {
		return err
	}
	slog.Info("trade task requeued", "task_id", id)
	return nil
}
