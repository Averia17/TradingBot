package main

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"tradingbot/trade-events/internal/outbox"
)

func startRelayHealth(queue *outbox.Outbox, producer *kgo.Client, topic string, source *outbox.PaperSource) func() {
	addr := os.Getenv("TRADINGBOT_TRADE_EVENTS_HEALTH_LISTEN")
	if addr == "" {
		return func() {}
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		slog.Error("trade-events readiness listener unavailable")
		return func() {}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", outbox.Readiness(queue, producer, topic, source))
	server := http.Server{Handler: mux, ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8 << 10}
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("trade-events readiness HTTP server stopped")
		}
	}()
	return func() { _ = server.Close() }
}
