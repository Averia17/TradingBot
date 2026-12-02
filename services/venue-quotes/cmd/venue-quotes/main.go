package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/quote_http"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx)
	stop()
	if err != nil {
		slog.Error("venue quote service stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	if name := os.Getenv("TRADINGBOT_QUOTE_PROVIDER"); name != "" && name != "jupiter" {
		return errors.New("TRADINGBOT_QUOTE_PROVIDER must be jupiter when set")
	}
	development, err := jupiter.DevelopmentMode(os.Getenv)
	if err != nil {
		return err
	}
	var provider quote_http.Provider
	if !development {
		apiKey, err := jupiter.ReadAPIKey(os.Getenv)
		if err != nil {
			return err
		}
		client := jupiter.New(apiKey)
		defer client.CloseIdleConnections()
		provider = client
	}

	address := os.Getenv("TRADINGBOT_QUOTE_LISTEN")
	if address == "" {
		address = "127.0.0.1:18083"
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	server := &http.Server{
		Handler: quote_http.Handler(provider), ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout: 3 * time.Second, WriteTimeout: 13 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 * 1024,
	}
	done := make(chan struct{})
	stopShutdown := context.AfterFunc(ctx, func() {
		defer close(done)
		shutdown, cancel := context.WithTimeout(context.Background(), 6*time.Second)
		defer cancel()
		if server.Shutdown(shutdown) != nil {
			_ = server.Close()
		}
	})
	slog.Info("venue quote service listening", "address", listener.Addr().String())
	err = server.Serve(listener)
	if !stopShutdown() {
		<-done
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
