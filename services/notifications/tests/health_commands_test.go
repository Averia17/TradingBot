package tests

import (
	"context"
	"fmt"
	"net/http"
	"strings"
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
	stub.command(2, ownerID, "/health")
	message := reply(t, ctx, stub).Text
	for _, line := range []string{"OK · Trading API / PostgreSQL", "НЕ OK · Jupiter / signer_ssh (authentication_failed)",
		"OK · Jupiter / submission_db", "НЕ OK · External API (HTTP 302)"} {
		if !strings.Contains(message, line) || strings.Contains(message, api.URL) {
			t.Fatalf("unexpected health report %q", message)
		}
	}
}
