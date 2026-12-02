package tests

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReservationBridgeCommand_SecretFile(t *testing.T) {
	binary := buildCommand(t, "jupiter-reservation-bridge")
	path := filepath.Join(t.TempDir(), "reservation-token")
	token := strings.Repeat("a", 64)
	if err := os.WriteFile(path, []byte(token+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	settings := []string{
		"TRADINGBOT_JUPITER_RESERVATION_LISTEN=" + strings.TrimPrefix(server.URL, "http://"),
		"TRADINGBOT_ENV=prod",
		"TRADINGBOT_JUPITER_WALLET=" + usdcMint,
		"TRADINGBOT_JUPITER_RESERVATION_DATABASE_URL=postgresql://test@127.0.0.1:1/reservation",
		"TRADINGBOT_JUPITER_RESERVATION_TOKEN_FILE=" + path,
	}
	output, err := runCommand(t, binary, settings, "--health")
	if err != nil || strings.Contains(string(output), token) {
		t.Fatalf("expected file-backed configuration to reach health check: %v, %s", err, output)
	}

	output, err = runCommand(t, binary, append(settings, "TRADINGBOT_JUPITER_RESERVATION_TOKEN="+token), "--health")
	if err == nil || !strings.Contains(string(output), "configure only one source") || strings.Contains(string(output), token) {
		t.Fatalf("expected conflicting sources to fail without credentials in output: %v, %s", err, output)
	}
}
