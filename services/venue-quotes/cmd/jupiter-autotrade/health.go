package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const signerHealthTTL = time.Minute
const healthAddressEnv = "TRADINGBOT_JUPITER_HEALTH_LISTEN"

func scheduleHealthAddresses(getenv func(string) string) (string, string, error) {
	address := getenv(healthAddressEnv)
	if address == "" {
		address = "127.0.0.1:8087"
	}
	host, port, err := net.SplitHostPort(address)
	ip := net.ParseIP(host)
	if err != nil || port == "" || (host != "" && !ip.IsLoopback() && !ip.IsUnspecified()) {
		return "", "", errors.New("Jupiter health listener requires a loopback or wildcard address")
	}
	if host == "::" {
		host = "::1"
	} else if host == "" || host == "0.0.0.0" {
		host = "127.0.0.1"
	}
	return address, "http://" + net.JoinHostPort(host, port) + "/healthz", nil
}

func scheduleHealth(ctx context.Context, getenv func(string) string) error {
	_, target, err := scheduleHealthAddresses(getenv)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return errors.New("invalid Jupiter health probe address")
	}
	client := http.Client{Timeout: time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("scheduled Jupiter trading health probe unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusNoContent {
		return errors.New("scheduled Jupiter trading is not ready")
	}
	return nil
}

// Each readiness listener serializes probes, so one cache can serve all its requests.
type signerHealthCache struct {
	checks    map[string]string
	expiresAt time.Time
}

func (cache *signerHealthCache) check(ctx context.Context, signer func() *jupiter_autotrade.SSHSigner) map[string]string {
	if time.Now().Before(cache.expiresAt) {
		return cache.checks
	}
	cache.checks = signerHealth(ctx, signer())
	// Unavailable dependencies also consume quota when probed repeatedly.
	cache.expiresAt = time.Now().Add(signerHealthTTL)
	return cache.checks
}

func startHealth(getenv func(string) string, accountDSN, executionDSN string, ready func() bool) (func(), error) {
	address, _, err := scheduleHealthAddresses(getenv)
	if err != nil {
		return nil, err
	}
	var signerCache signerHealthCache
	return startReadiness(address, ready, func(ctx context.Context) map[string]string {
		return autotradeHealth(ctx, getenv, accountDSN, executionDSN, &signerCache, ready())
	})
}

func startReadiness(address string, ready func() bool, probe func(context.Context) map[string]string) (func(), error) {
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, errors.New("cannot listen for Jupiter autotrade health queries")
	}
	mux := http.NewServeMux()
	if ready != nil {
		mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
			if !ready() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})
	}
	inFlight := make(chan struct{}, 1)
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		select {
		case inFlight <- struct{}{}:
			defer func() { <-inFlight }()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		checks := probe(ctx)
		status := http.StatusOK
		for _, code := range checks {
			if code != "ok" {
				status = http.StatusServiceUnavailable
				break
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"checks": checks})
	})
	server := http.Server{Handler: mux, ReadHeaderTimeout: time.Second, ReadTimeout: 2 * time.Second,
		WriteTimeout: 5 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8 << 10}
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("Jupiter readiness HTTP server stopped")
		}
	}()
	return func() { _ = server.Close() }, nil
}

// serveSignerHealth probes the isolated signer without running the trading schedule.
func serveSignerHealth(ctx context.Context, getenv func(string) string) error {
	address := getenv(healthAddressEnv)
	if address == "" {
		return errors.New("configure TRADINGBOT_JUPITER_HEALTH_LISTEN for signer readiness")
	}
	config, err := readConfig(getenv(configEnv), "")
	if err != nil {
		return err
	}
	signer, err := configuredSigner(config)
	if err != nil {
		return err
	}
	var signerCache signerHealthCache
	stop, err := startReadiness(address, nil, func(ctx context.Context) map[string]string {
		return signerCache.check(ctx, func() *jupiter_autotrade.SSHSigner { return signer })
	})
	if err != nil {
		return err
	}
	defer stop()
	<-ctx.Done()
	return nil
}

func autotradeHealth(ctx context.Context, getenv func(string) string, accountDSN, executionDSN string, signerCache *signerHealthCache, ready bool) map[string]string {
	policy, policyErr := jupiter_signer_runtime.ReadOwnerPolicy(getenv)
	config, configErr := readConfig(getenv(configEnv), policy.Owner())
	checks := []struct {
		component string
		check     func() string
	}{
		{"scheduler", func() string { return dependencyStatus(ready, "preflight_not_ready") }},
		{"owner_policy", func() string {
			if policyErr != nil || !policy.AllowsAutomation() {
				return "inactive_or_invalid"
			}
			return "ok"
		}},
		{"reservation_db", func() string { return checkCode(pingDatabase(ctx, accountDSN), "database_unavailable") }},
		{"submission_db", func() string { return checkCode(pingDatabase(ctx, executionDSN), "database_unavailable") }},
		{"trading_api_auth", func() string {
			token, err := secret_file.Value(getenv, researchTokenEnv)
			source, configError := configuredResearchSource(config, getenv, token)
			if configErr != nil || err != nil || configError != nil {
				return "invalid_configuration"
			}
			defer source.CloseIdleConnections()
			return checkCode(source.CheckAccess(ctx), "authenticated_read_failed")
		}},
		{"solana_rpc", func() string {
			rpcURL, err := secret_file.Value(getenv, rpcEnv)
			chain, configError := solana_balance.New(rpcURL, policy.Owner(), 0)
			if err != nil || configError != nil {
				return "invalid_configuration"
			}
			defer chain.CloseIdleConnections()
			_, _, err = chain.LatestBlockhash(ctx)
			return checkCode(err, "mainnet_read_failed")
		}},
		{"jupiter_price_api", func() string {
			key, err := secret_file.Value(getenv, jupiter.APIKeyEnv)
			if err != nil || key == "" {
				return "missing_credentials"
			}
			market := jupiter.New(key)
			defer market.CloseIdleConnections()
			_, err = market.Price(ctx, wrappedSOLMint)
			return jupiterReadCode(err, "price_read_failed")
		}},
	}
	codes := make([]string, len(checks))
	var workers sync.WaitGroup
	var signerReport map[string]string
	workers.Go(func() {
		signerReport = signerCache.check(ctx, func() *jupiter_autotrade.SSHSigner {
			if configErr != nil {
				return nil
			}
			signer, _ := configuredSigner(config)
			return signer
		})
	})
	for i, check := range checks {
		workers.Go(func() { codes[i] = check.check() })
	}
	workers.Wait()
	report := make(map[string]string, len(checks))
	for i, check := range checks {
		report[check.component] = codes[i]
	}
	maps.Copy(report, signerReport)
	return report
}

func signerHealth(ctx context.Context, signer *jupiter_autotrade.SSHSigner) map[string]string {
	checks := map[string]string{
		"signer_ssh": "invalid_configuration", "signer_budget_db": "probe_unavailable",
		"coinbase_cdp": "probe_unavailable", "signer_solana_rpc": "probe_unavailable",
	}
	if signer == nil {
		return checks
	}
	report, err := signer.Readiness(ctx)
	switch {
	case err == nil:
		checks["signer_ssh"] = "ok"
		checks["signer_budget_db"] = dependencyStatus(report.BudgetDB, "database_unavailable")
		checks["coinbase_cdp"] = dependencyStatus(report.CDP, "authenticated_read_failed")
		checks["signer_solana_rpc"] = dependencyStatus(report.Solana, "mainnet_read_failed")
	case ctx.Err() != nil:
		checks["signer_ssh"] = "timeout"
	case errors.Is(err, jupiter_autotrade.ErrSignerSSHAuthentication):
		checks["signer_ssh"] = "authentication_or_host_key_failed"
	case errors.Is(err, jupiter_autotrade.ErrSignerSSHConnection):
		checks["signer_ssh"] = "connection_failed"
	default:
		checks["signer_ssh"] = "readiness_command_failed"
	}
	return checks
}

func jupiterReadCode(err error, failure string) string {
	if errors.Is(err, quotes.ErrRateLimited) {
		return "rate_limited"
	}
	return checkCode(err, failure)
}

func dependencyStatus(ok bool, failure string) string {
	if ok {
		return "ok"
	}
	return failure
}

func pingDatabase(ctx context.Context, dsn string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	return conn.Ping(ctx)
}

func checkCode(err error, failure string) string {
	if err != nil {
		return failure
	}
	return "ok"
}
