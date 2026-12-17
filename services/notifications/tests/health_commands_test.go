package tests

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tradingbot/notifications/internal/notifications"
)

func TestHealthCommand(t *testing.T) {
	api := testServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			fmt.Fprint(w, `{"status":"ok","storage_enabled":true}`)
		case "/checks":
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"checks":{"signer_ssh":"authentication_failed","submission_db":"ok"}}`)
		default:
			http.Redirect(w, r, "/readyz", http.StatusFound)
		}
	})
	bot, stub := telegramCommands(t)
	cmd, err := notifications.NewPortfolioCommands(bot, "", fmt.Sprint(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`[{"name":"Trading API / PostgreSQL","url":%q,"mode":"storage"},
		{"name":"Jupiter","url":%q,"mode":"checks"},{"name":"External API","url":%q}]`,
		api.URL+"/readyz", api.URL+"/checks", api.URL+"/redirect")
	if err := cmd.ConfigureHealth(config, nil, nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	done := make(chan struct{})
	go func() { defer close(done); cmd.Run(ctx) }()
	defer func() { cancel(); <-done }()
	stub.command(1, ownerID+1, "/health")
	waitFor(t, ctx, func() bool { return stub.offset.Load() == 2 })
	if len(stub.replies) != 0 {
		t.Fatal("unauthorized user received a health report")
	}
	stub.command(2, ownerID, "/start")
	button := findButton(t, reply(t, ctx, stub), "Состояние системы")
	stub.click(3, ownerID+1, button)
	waitFor(t, ctx, func() bool { return stub.offset.Load() == 4 })
	if len(stub.replies) != 0 || stub.clicks.Load() != 0 {
		t.Fatal("unauthorized user opened diagnostics")
	}
	stub.click(4, ownerID, button)
	summary := reply(t, ctx, stub)
	if !summary.Edited || !strings.Contains(summary.Text, "Сбоев — 2 · проверок пройдено — 3") ||
		!strings.Contains(summary.Text, "Jupiter / signer_ssh (authentication_failed)") ||
		!strings.Contains(summary.Text, "External API (HTTP 302)") || strings.Contains(summary.Text, "OK ·") ||
		strings.Contains(summary.Text, api.URL) {
		t.Fatalf("unexpected health summary %q", summary.Text)
	}
	stub.click(5, ownerID, findButton(t, summary, "Все проверки"))
	full := reply(t, ctx, stub).Text
	failure := strings.Index(full, "External API (HTTP 302)")
	success := strings.Index(full, "OK · Trading API / PostgreSQL")
	if failure < 0 || success < failure || !strings.Contains(full, "OK · Jupiter / submission_db") ||
		strings.Contains(full, api.URL) {
		t.Fatalf("unexpected full health report %q", full)
	}
	stub.command(6, ownerID, "/healthcheck")
	if got := reply(t, ctx, stub).Text; got != summary.Text {
		t.Fatalf("manual command should return the summary: %q", got)
	}
}

func TestHealthAlertWithoutTelegramCommand(t *testing.T) {
	api := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"checks":{"scheduler":"preflight_not_ready","submission_db":"ok"}}`)
	})
	bot, stub := telegramCommands(t)
	cmd, err := notifications.NewPortfolioCommands(bot, "", fmt.Sprint(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`[{"name":"Jupiter","url":%q,"mode":"checks","alert":true,"startup_grace_seconds":1}]`, api.URL)
	if err := cmd.ConfigureHealth(config, nil, nil); err != nil {
		t.Fatal(err)
	}
	message := reply(t, runCommands(t, cmd), stub).Text
	if !strings.Contains(message, "Jupiter") || !strings.Contains(message, "scheduler") ||
		!strings.Contains(message, "preflight_not_ready") || strings.Contains(message, "submission_db") || strings.Contains(message, api.URL) {
		t.Fatalf("unexpected automatic alert %q", message)
	}
}

func TestHealthAlertWaitsForStartup(t *testing.T) {
	var probes atomic.Int32
	recovered := make(chan struct{})
	api := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		switch probes.Add(1) {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprint(w, `{"checks":{"scheduler":"preflight_not_ready"}}`)
			return
		case 2:
			close(recovered)
		}
		fmt.Fprint(w, `{"checks":{"scheduler":"ok"}}`)
	})
	bot, stub := telegramCommands(t)
	cmd, err := notifications.NewPortfolioCommands(bot, "", fmt.Sprint(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`[{"name":"Jupiter","url":%q,"mode":"checks","alert":true}]`, api.URL)
	if err := cmd.ConfigureHealth(config, nil, nil); err != nil {
		t.Fatal(err)
	}
	ctx := runCommands(t, cmd)
	select {
	case message := <-stub.replies:
		t.Fatalf("startup failure sent an alert: %q", message.Text)
	case <-recovered:
	case <-ctx.Done():
		t.Fatal("startup health check did not recover")
	}
	stub.command(1, ownerID, "/health")
	if message := reply(t, ctx, stub).Text; !strings.Contains(message, "Проверок пройдено — 2") {
		t.Fatalf("expected the health report without a startup alert, got %q", message)
	}
}

func TestHealthDetailsKeepOneCard(t *testing.T) {
	checks := make(map[string]string)
	for i := range 16 {
		checks[fmt.Sprintf("check_%02d_%s", i, strings.Repeat("x", 36))] = "ok"
	}
	var requests atomic.Int32
	api := testServer(t, func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"checks": checks})
	})
	bot, stub := telegramCommands(t)
	cmd, err := notifications.NewPortfolioCommands(bot, "", fmt.Sprint(ownerID))
	if err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`[{"name":%q,"url":%q,"mode":"checks"}]`, strings.Repeat("Service ", 7)+"A", api.URL)
	if err := cmd.ConfigureHealth(config, nil, nil); err != nil {
		t.Fatal(err)
	}
	ctx := runCommands(t, cmd)
	stub.command(1, ownerID, "/health details")
	first := reply(t, ctx, stub)
	stub.click(2, ownerID, findButton(t, first, "Следующая →"))
	second := reply(t, ctx, stub)
	if !second.Edited || !strings.Contains(second.Text, "Страница 2 из 2") || requests.Load() != 1 {
		t.Fatalf("diagnostic paging did not reuse the existing report: %+v, probes=%d", second, requests.Load())
	}
}
