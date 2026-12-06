package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"golang.org/x/sync/errgroup"

	"tradingbot/trade-events/internal/kafka"
	"tradingbot/trade-events/internal/outbox"
)

func runAlerts(ctx context.Context, address string) error {
	dsn := os.Getenv("TRADINGBOT_DATABASE_URL")
	if dsn == "" {
		return errors.New("operations outbox requires TRADINGBOT_DATABASE_URL")
	}
	config, err := kafka.ReadConfig()
	if err != nil {
		return err
	}
	token, err := alertToken()
	if err != nil {
		return err
	}
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	queue, err := outbox.Open(startup, dsn)
	cancel()
	if err != nil {
		return err
	}
	defer queue.Close()
	producer, err := kgo.NewClient(kgo.SeedBrokers(config.Brokers...), kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.RecordDeliveryTimeout(10*time.Second))
	if err != nil {
		return errors.New("invalid operations Kafka configuration")
	}
	defer producer.Close()
	handler, err := queue.AlertHandler(token, producer)
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return err
	}
	group, runCtx := errgroup.WithContext(ctx)
	server := http.Server{Handler: handler, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 4 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 20 * time.Second, MaxHeaderBytes: 8 << 10,
		BaseContext: func(net.Listener) context.Context { return runCtx }}
	group.Go(func() error {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	})
	group.Go(func() error {
		err := queue.RelayAlerts(runCtx, producer)
		if err == nil && runCtx.Err() == nil {
			return errors.New("operations outbox relay stopped")
		}
		return err
	})
	group.Go(func() error {
		<-runCtx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return server.Shutdown(shutdown)
	})
	return group.Wait()
}

func alertToken() (string, error) {
	token := os.Getenv("TRADINGBOT_ALERT_TOKEN")
	path := os.Getenv("TRADINGBOT_ALERT_TOKEN_FILE")
	if path == "" {
		return token, nil
	}
	if token != "" {
		return "", errors.New("configure only one operations alert token source")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", errors.New("cannot open operations alert token file")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, 257))
	if err != nil || len(raw) > 256 {
		return "", errors.New("cannot read operations alert token file")
	}
	return strings.TrimSpace(string(raw)), nil
}
