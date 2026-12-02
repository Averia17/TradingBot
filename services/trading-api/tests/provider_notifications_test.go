package tests

import (
	"context"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestPreparedProviderPaperNotifications(t *testing.T) {
	dsn := os.Getenv("TRADINGBOT_TEST_PROVIDER_NOTIFICATION_DSN")
	if dsn == "" {
		t.Skip("runs against the account created by the prepared-provider rehearsal")
	}
	events := os.Getenv("TRADINGBOT_TEST_PROVIDER_NOTIFICATION_FILLS")
	brokers := os.Getenv("TRADINGBOT_TEST_KAFKA_BROKERS")
	if events == "" || brokers == "" {
		t.Fatal("provider delivery rehearsal requires the recorded fills and a disposable Kafka broker")
	}
	owner := startAccounts(t, dsn)
	relayDSN := isolatedDatabase(t, dsn, "trade_delivery_")
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "test", "-mod=readonly", "-count=1", "-v",
		"-run", "^TestJupiterPaperFillsReachTelegram$", "./tests")
	cmd.Dir = "../../notifications"
	cmd.Env = commandEnv(
		"TRADINGBOT_TEST_JUPITER_NOTIFICATION_DSN="+relayDSN,
		"TRADINGBOT_TEST_JUPITER_NOTIFICATION_EVENTS="+events,
		"TRADINGBOT_TEST_JUPITER_NOTIFICATION_ACCOUNTS_URL="+owner.url,
		"TRADINGBOT_TEST_JUPITER_NOTIFICATION_TOKEN="+outboxToken,
		"TRADINGBOT_TEST_KAFKA_BROKERS="+brokers,
	)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("deliver provider paper fills through Kafka and Telegram: %v: %s", err, output)
	} else {
		t.Logf("%s", output)
	}
}
