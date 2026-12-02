package tests

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResearchAccess(t *testing.T) {
	scheduler, worker := strings.Repeat("a", 64), strings.Repeat("b", 64)
	dsn, err := url.Parse(database(t))
	if err != nil {
		t.Fatal("invalid fixture database URL")
	}
	credentials := []string{
		"TRADINGBOT_ENV=prod",
		"TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN_FILE=" + writeCredential(t, scheduler),
		"TRADINGBOT_RESEARCH_WORKER_TOKEN_FILE=" + writeCredential(t, worker),
	}
	if password, ok := dsn.User.Password(); ok {
		dsn.User = url.User(dsn.User.Username())
		credentials = append(credentials, "TRADINGBOT_DATABASE_PASSWORD_FILE="+writeCredential(t, password))
	}
	api := startTradingAPI(t, append(credentials, "TRADINGBOT_DATABASE_URL="+dsn.String())...)
	t.Run("success", func(t *testing.T) {
		client := api
		client.token = scheduler
		client.request(t, http.MethodGet, jobsPath+"/access", nil, http.StatusOK)
	})
	t.Run("wrong_role", func(t *testing.T) {
		client := api
		client.token = worker
		client.request(t, http.MethodGet, jobsPath+"/access", nil, http.StatusUnauthorized)
	})
}

func writeCredential(t *testing.T, value string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "credential")
	if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTradingAPIRefusesUnsafeConfiguration(t *testing.T) {
	binary := buildCommand(t, "trading-api")
	for _, tc := range []struct {
		name string
		args []string
		env  []string
		want string
	}{
		{"production_roles_missing", nil, []string{"TRADINGBOT_ENV=prod"}, "distinct 64-character hexadecimal scheduler and worker tokens"},
		{"conflicting_role_sources", nil, []string{
			"TRADINGBOT_RESEARCH_WORKER_TOKEN=" + strings.Repeat("b", 64),
			"TRADINGBOT_RESEARCH_WORKER_TOKEN_FILE=" + writeCredential(t, strings.Repeat("c", 64)),
		}, "configure one source for TRADINGBOT_RESEARCH_WORKER_TOKEN"},
		{"conflicting_database_password", nil, []string{
			"TRADINGBOT_DATABASE_URL=postgresql://test:test@127.0.0.1:1/test",
			"TRADINGBOT_DATABASE_PASSWORD_FILE=" + writeCredential(t, "fixture-password"),
		}, "requires a passwordless PostgreSQL URL"},
		{"non_loopback_opt_in", []string{"--listen", "0.0.0.0:0", "--allow-unauthenticated-loopback"}, nil, "requires a numeric loopback listener"},
		{"production_local_opt_in", []string{"--allow-unauthenticated-loopback"}, []string{
			"TRADINGBOT_ENV=prod",
			"TRADINGBOT_JUPITER_AUTOTRADE_RESEARCH_TOKEN=" + strings.Repeat("a", 64),
			"TRADINGBOT_RESEARCH_WORKER_TOKEN=" + strings.Repeat("b", 64),
		}, "requires a numeric loopback listener outside production"},
		{"paper_reuses_internal_token", nil, []string{
			"TRADINGBOT_PAPER_INTERNAL_TOKEN=" + strings.Repeat("a", 64),
			"TRADINGBOT_PAPER_API_TOKEN=" + strings.Repeat("a", 64),
		}, "paper API token must be distinct"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, tc.args...)
			cmd.Env = commandEnv(tc.env...)
			output, err := cmd.CombinedOutput()
			if err == nil || !bytes.Contains(output, []byte(tc.want)) {
				t.Fatalf("want safe startup error %q, got %v: %s", tc.want, err, output)
			}
		})
	}
}

func TestPaperFacadeAccess(t *testing.T) {
	accounts := startHTTP(t, http.HandlerFunc(missingAccountHandler), "")
	accountEnv := []string{
		"TRADINGBOT_ACCOUNTS_URL=" + accounts.url,
		"TRADINGBOT_PAPER_INTERNAL_TOKEN=" + accountToken,
	}
	paperToken := strings.Repeat("c", 64)
	api := startTradingAPI(t, append(accountEnv, "TRADINGBOT_PAPER_API_TOKEN_FILE="+writeCredential(t, paperToken))...)
	api.request(t, http.MethodGet, accountPath, nil, http.StatusUnauthorized)
	api.request(t, http.MethodPost, "/v1/paper/accounts", object{}, http.StatusUnauthorized)
	api.token = accountToken
	api.request(t, http.MethodGet, accountPath, nil, http.StatusUnauthorized)
	api.token = paperToken
	requireError(t, api.request(t, http.MethodGet, accountPath, nil, http.StatusNotFound), "paper_record_not_found")

	disabled := startTradingAPI(t, accountEnv...)
	disabled.request(t, http.MethodGet, accountPath, nil, http.StatusNotFound)
	disabled.request(t, http.MethodGet, "/v1/capabilities", nil, http.StatusOK)

	local := startTradingAPIWithArgs(t, []string{"--allow-unauthenticated-loopback"}, accountEnv...)
	requireError(t, local.request(t, http.MethodGet, accountPath, nil, http.StatusNotFound), "paper_record_not_found")
}

func TestOfflineCommandsSuccess(t *testing.T) {
	for _, tc := range []struct {
		command string
		input   string
		args    []string
		want    string
	}{
		{"paper-quote-compare", "", []string{"--input", "testdata/valid-paper-quote-comparison.json"}, `"effective_usd":"100.25"`},
		{"perp-screen", "valid-perp-research-study", nil, `"scenario_headroom_usd":"431.88"`},
		{"equity-route", "", []string{"--study", "testdata/valid-equity-route-study.json", "--theses", "testdata/valid-equity-route-theses.json"}, `"candidates":`},
	} {
		t.Run(tc.command, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), buildCommand(t, tc.command), tc.args...)
			if tc.input != "" {
				cmd.Stdin = bytes.NewReader(fixture(t, tc.input))
			}
			out, err := cmd.CombinedOutput()
			if err != nil || !bytes.Contains(out, []byte(tc.want)) {
				t.Fatalf("%s = %s (%v), want %s", tc.command, out, err, tc.want)
			}
		})
	}
}
