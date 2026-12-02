package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/journal"
	"tradingbot/short-execution/internal/phoenix_adapter"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "intent" {
		if err := liveIntent(os.Args[2:], os.Stdout, time.Now()); err != nil && !errors.Is(err, flag.ErrHelp) {
			slog.Error("short intent refused", "error", err)
			os.Exit(1)
		}
		return
	}
	listen := flag.String("listen", "127.0.0.1:8085", "short execution HTTP listen address")
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *listen); err != nil {
		slog.Error("short execution stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, address string) error {
	enabled, err := shortsEnabled(os.Getenv("TRADINGBOT_SHORTS_ENABLED"))
	if err != nil {
		return err
	}
	var (
		adapter execution.Adapter
		store   *journal.Store
		token   string
	)
	if enabled {
		startup, cancel := context.WithTimeout(ctx, 15*time.Second)
		adapter, store, token, err = loadLive(startup)
		cancel()
		if err != nil {
			return err
		}
		defer store.Close()
	}
	handler, err := execution.Handler(enabled, token, adapter, store)
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: handler, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 8 * time.Second,
		WriteTimeout: 25 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 << 10,
		BaseContext: func(net.Listener) context.Context { return ctx },
	}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	slog.Info("short execution listening", "address", listener.Addr(), "shorts_enabled", enabled)
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			return err
		}
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func shortsEnabled(value string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "false":
		return false, nil
	case "true":
		return true, nil
	default:
		return false, errors.New("TRADINGBOT_SHORTS_ENABLED must be true or false")
	}
}

func loadLive(ctx context.Context) (execution.Adapter, *journal.Store, string, error) {
	var config struct {
		Adapter            string                 `json:"adapter"`
		AutomationApproved bool                   `json:"venue_automation_approved"`
		Phoenix            phoenix_adapter.Config `json:"phoenix"`
	}
	raw, err := readFile("TRADINGBOT_SHORTS_CONFIG_FILE", 64<<10)
	if err != nil || execution.Decode(raw, &config) != nil || !config.AutomationApproved {
		return nil, nil, "", errors.New("live shorts require an owner configuration with verified venue approval")
	}
	token, err := readFile("TRADINGBOT_SHORTS_TOKEN_FILE", 256)
	if err != nil || len(token) < 32 || strings.ContainsAny(string(token), " \r\n\t") {
		return nil, nil, "", errors.New("invalid live short control token")
	}
	dsn, err := readFile("TRADINGBOT_SHORTS_DATABASE_URL_FILE", 4096)
	if err != nil {
		return nil, nil, "", err
	}
	var adapter execution.Adapter
	switch config.Adapter {
	case "phoenix":
		rpc, err := readFile("TRADINGBOT_SHORTS_RPC_URL_FILE", 4096)
		if err != nil {
			return nil, nil, "", err
		}
		adapter, err = phoenix_adapter.New(ctx, config.Phoenix, string(rpc))
		if err != nil {
			return nil, nil, "", errors.New("Phoenix adapter startup refused")
		}
	default:
		return nil, nil, "", errors.New("unsupported live short adapter")
	}
	store, err := journal.Open(ctx, string(dsn))
	if err != nil {
		return nil, nil, "", errors.New("live short journal startup refused")
	}
	return adapter, store, string(token), nil
}

func readFile(variable string, limit int64) ([]byte, error) {
	path := os.Getenv(variable)
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read " + variable)
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(raw) == 0 || int64(len(raw)) > limit {
		return nil, errors.New("invalid content in " + variable)
	}
	return []byte(strings.TrimSpace(string(raw))), nil
}
