// jupiter-reservation-bridge serves the signer-facing account writer boundary.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_reservation_http"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const containerListen = "0.0.0.0:18087"

type config struct {
	listen           string
	wallet           string
	databaseURL      string
	token            string
	controlToken     string
	initialTradeMode jupiter_autotrade.TradeMode
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch {
	case len(os.Args) == 1:
		err = run(ctx)
	case len(os.Args) == 2 && os.Args[1] == "--health":
		err = checkHealth(ctx)
	default:
		err = errors.New("usage: jupiter-reservation-bridge [--health]")
	}
	if err != nil {
		slog.Error("Jupiter reservation bridge stopped", "error", err)
		os.Exit(1)
	}
}

func readConfig(getenv func(string) string) (config, error) {
	if err := solana_balance.ConfigureXStockRegistry(getenv); err != nil {
		return config{}, err
	}
	mode := getenv(jupiter.EnvironmentEnv)
	if mode == "dev" {
		return config{}, errors.New("live Jupiter reservations are disabled in development")
	}
	databaseURL, err := secret_file.DatabaseURL(getenv, "TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL")
	if err != nil {
		return config{}, err
	}
	token, err := secret_file.Value(getenv, "TRADINGBOT_JUPITER_RESERVATION_TOKEN")
	if err != nil {
		return config{}, err
	}
	cfg := config{
		listen:      getenv("TRADINGBOT_JUPITER_RESERVATION_LISTEN"),
		wallet:      getenv("TRADINGBOT_JUPITER_WALLET"),
		databaseURL: databaseURL,
		token:       token,
	}
	if cfg.listen == "" {
		cfg.listen = "127.0.0.1:18087"
	}
	host, port, err := net.SplitHostPort(cfg.listen)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	allowedAddress := net.ParseIP(host).IsLoopback() || (mode == "prod" && cfg.listen == containerListen)
	if err != nil || !allowedAddress || portErr != nil || portNumber == 0 {
		return config{}, errors.New("TRADINGBOT_JUPITER_RESERVATION_LISTEN requires a numeric loopback address and port")
	}
	if !solana_balance.ValidAddress(cfg.wallet) {
		return config{}, errors.New("TRADINGBOT_JUPITER_WALLET must be a Solana public address")
	}
	if cfg.databaseURL == "" {
		return config{}, errors.New("TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL is required")
	}
	if !jupiter_reservation_http.ValidToken(cfg.token) {
		return config{}, errors.New("TRADINGBOT_JUPITER_RESERVATION_TOKEN must be a valid bearer credential")
	}
	cfg.controlToken, err = secret_file.Value(getenv, jupiter_autotrade.ControlTokenEnv)
	if err != nil {
		return config{}, err
	}
	if cfg.controlToken != "" && (!jupiter_reservation_http.ValidToken(cfg.controlToken) || cfg.controlToken == cfg.token) {
		return config{}, errors.New("Jupiter trading control requires a separate bearer credential")
	}
	cfg.initialTradeMode, err = jupiter_autotrade.InitialTradeMode(getenv)
	if err != nil {
		return config{}, err
	}
	return cfg, nil
}

func checkHealth(ctx context.Context) error {
	cfg, err := readConfig(os.Getenv)
	if err != nil {
		return err
	}
	address := cfg.listen
	if address == containerListen {
		address = "127.0.0.1:18087"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+address+"/healthz", nil)
	if err != nil {
		return errors.New("invalid Jupiter reservation bridge readiness request")
	}
	client := &http.Client{Timeout: time.Second}
	response, err := client.Do(request)
	if err != nil {
		return errors.New("Jupiter reservation bridge is not ready")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return errors.New("Jupiter reservation bridge is not ready")
	}
	return nil
}

func run(ctx context.Context) error {
	cfg, err := readConfig(os.Getenv)
	if err != nil {
		return err
	}
	connect, cancel := context.WithTimeout(ctx, time.Minute)
	store, err := jupiter_signing.OpenPostgresReservations(connect, cfg.databaseURL, cfg.wallet)
	cancel()
	if err != nil {
		return errors.New("Jupiter reservation database unavailable")
	}
	defer store.Close()
	handler, err := jupiter_reservation_http.NewHandler(store, cfg.token)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	if cfg.controlToken != "" {
		connect, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		journal, err := jupiter_autotrade.OpenPostgres(connect, cfg.databaseURL)
		if err != nil {
			return err
		}
		defer journal.Close()
		control, err := journal.OpenControl(connect, cfg.wallet, cfg.initialTradeMode)
		if err != nil {
			return err
		}
		controlHandler, err := jupiter_autotrade.NewControlHandler(control, cfg.controlToken)
		if err != nil {
			return err
		}
		mux.Handle(jupiter_autotrade.ControlPath, controlHandler)
	}
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		if store.Ping(ctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"checks":{"reservation_db":"database_unavailable"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"checks":{"reservation_db":"ok"}}`))
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if store.Ping(ctx) != nil {
			http.Error(w, "reservation_database_unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.Handle("/", handler)
	listener, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return errors.New("Jupiter reservation bridge listener unavailable")
	}
	server := &http.Server{
		Handler: mux, ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 4 * time.Second,
		WriteTimeout: 6 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8 * 1024,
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
	slog.Info("Jupiter reservation bridge listening", "address", listener.Addr().String())
	err = server.Serve(listener)
	if !stopShutdown() {
		<-done
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
