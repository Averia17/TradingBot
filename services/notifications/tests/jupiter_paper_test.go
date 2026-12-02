package tests

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"tradingbot/notifications/internal/fill_event"
)

// TestJupiterPaperFillsReachTelegram consumes the exact outbox of the
// scheduled or provider-backed paper rehearsal through the isolated HTTP outbox.
func TestJupiterPaperFillsReachTelegram(t *testing.T) {
	dsn, raw := os.Getenv("TRADINGBOT_TEST_JUPITER_NOTIFICATION_DSN"), os.Getenv("TRADINGBOT_TEST_JUPITER_NOTIFICATION_EVENTS")
	source, token := os.Getenv("TRADINGBOT_TEST_JUPITER_NOTIFICATION_ACCOUNTS_URL"), os.Getenv("TRADINGBOT_TEST_JUPITER_NOTIFICATION_TOKEN")
	if dsn == "" && raw == "" && source == "" && token == "" {
		t.Skip("run through an opt-in scheduled or provider-backed Control rehearsal")
	}
	if !validNotificationDatabase(dsn) {
		t.Fatal("notification rehearsal requires an isolated loopback paper rehearsal schema")
	}
	accountsURL, err := url.Parse(source)
	if err != nil || accountsURL.Scheme != "http" || !numericNotificationLoopback(accountsURL.Host) ||
		accountsURL.User != nil || accountsURL.Path != "" || accountsURL.RawQuery != "" || accountsURL.Fragment != "" || token == "" {
		t.Fatal("notification rehearsal requires an authenticated loopback Accounts HTTP endpoint")
	}
	var payloads []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &payloads); err != nil || len(payloads) != 2 {
		t.Fatal("notification rehearsal requires the exact BUY and SELL ledger fills")
	}
	expected := make(map[string]fill_event.PaperEvent, 2)
	sides := [2]string{"BUY", "SELL"}
	for i, payload := range payloads {
		event, err := fill_event.DecodePaper(payload)
		if err != nil || event.Side != sides[i] || event.ResearchJobID == "" {
			t.Fatalf("invalid committed paper fill for leg %d", i+1)
		}
		expected[event.ID] = event
	}
	if len(expected) != 2 {
		t.Fatal("paper fills did not produce distinct identities")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	const topic = fill_event.PaperTopic
	brokers, client := connectKafka(t, ctx, true)
	for _, address := range brokers {
		if !numericNotificationLoopback(address) {
			t.Fatal("notification rehearsal Kafka brokers must use explicit loopback addresses")
		}
	}
	group := "jupiter-paper-notifications-" + strings.ToLower(rand.Text())
	start := startOffset(t, ctx, client, topic, group)
	observer, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{
		topic: {0: kgo.NewOffset().At(start)},
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	startPaperNotificationRelay(t, ctx, dsn, source, token, brokers)

	deliveries := make(chan string, 3)
	telegram := rehearsalTelegram(t, expected, deliveries)
	done := startConsumer(t, ctx, brokers, topic, group, telegram)

	for seen := make(map[string]bool, 2); len(seen) < len(expected); {
		fetch := observer.PollRecords(ctx, len(expected)-len(seen))
		if err := fetch.Err(); err != nil {
			t.Fatal(err)
		}
		for _, record := range fetch.Records() {
			event, err := fill_event.DecodePaper(record.Value)
			if err != nil || seen[event.ID] || string(record.Key) != event.ID || expected[event.ID] != event {
				t.Fatalf("Kafka record does not match an exact booked paper fill: partition=%d offset=%d", record.Partition, record.Offset)
			}
			seen[event.ID] = true
		}
	}
	for delivered := make(map[string]bool, 2); len(delivered) < len(expected); {
		select {
		case id := <-deliveries:
			if delivered[id] {
				t.Fatal("duplicate Telegram delivery in the controlled rehearsal")
			}
			delivered[id] = true
		case consumerErr := <-done:
			t.Fatalf("notification consumer stopped early: %v", consumerErr)
		case <-ctx.Done():
			t.Fatal("Telegram fixture did not confirm both paper messages")
		}
	}
	waitForCommit(t, ctx, observer, topic, group, start+2)
	waitForAccountAcknowledgements(t, ctx, source, token)
	if endOffset(t, ctx, observer, topic) != start+2 || len(deliveries) != 0 {
		t.Fatal("Kafka/Telegram rehearsal produced an unexpected number of messages")
	}
	t.Log("the two exact committed ledger fills reached Kafka and Telegram and were acknowledged")
}

var paperNotificationSchema = regexp.MustCompile(`^trade_delivery_[a-z0-9]+$`)

func validNotificationDatabase(dsn string) bool {
	uri, err := url.Parse(dsn)
	if err != nil || (uri.Scheme != "postgresql" && uri.Scheme != "postgres") ||
		!numericNotificationLoopback(uri.Host) || uri.User == nil || uri.User.Username() == "" ||
		uri.Opaque != "" || uri.Fragment != "" || strings.Count(uri.Path, "/") != 1 || len(uri.Path) < 2 {
		return false
	}
	params, err := url.ParseQuery(uri.RawQuery)
	return err == nil && len(params) == 2 && len(params["sslmode"]) == 1 && params.Get("sslmode") == "disable" &&
		len(params["search_path"]) == 1 && paperNotificationSchema.MatchString(params.Get("search_path"))
}

func numericNotificationLoopback(address string) bool {
	host, port, err := net.SplitHostPort(address)
	if err != nil || (host != "127.0.0.1" && host != "::1") {
		return false
	}
	number, err := strconv.ParseUint(port, 10, 16)
	return err == nil && number > 0
}

func startPaperNotificationRelay(t *testing.T, ctx context.Context, dsn, source, token string, brokers []string) {
	t.Helper()
	name := "paper-notification-relay"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	binary := filepath.Join(t.TempDir(), name)
	build := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", binary, "./cmd/trade-events")
	build.Dir = filepath.Join("..", "..", "trade-events")
	build.Env = append(os.Environ(), "GOWORK=off")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build paper outbox relay: %v\n%s", err, output)
	}
	relay := exec.CommandContext(ctx, binary, "-paper-ledger")
	for _, entry := range os.Environ() {
		name, _, _ := strings.Cut(entry, "=")
		name = strings.ToUpper(name)
		if !strings.HasPrefix(name, "TRADINGBOT_") && !strings.HasPrefix(name, "PG") {
			relay.Env = append(relay.Env, entry)
		}
	}
	relay.Env = append(relay.Env, "TRADINGBOT_DATABASE_URL="+dsn,
		"TRADINGBOT_ACCOUNTS_URL="+source, "TRADINGBOT_ACCOUNTS_OUTBOX_TOKEN="+token,
		"TRADINGBOT_KAFKA_BROKERS="+strings.Join(brokers, ","), "TRADINGBOT_TRADE_TOPIC="+fill_event.PaperTopic)
	relay.Stdout, relay.Stderr = os.Stdout, os.Stderr
	if err := relay.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = relay.Process.Kill()
		_ = relay.Wait()
	})
}

func waitForAccountAcknowledgements(t *testing.T, ctx context.Context, origin, token string) {
	t.Helper()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/internal/v1/paper/outbox/fills/next", nil)
		if err != nil {
			t.Fatal("create Accounts acknowledgement probe")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal("probe Accounts acknowledgement")
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusNoContent {
			return
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("Accounts acknowledgement probe returned HTTP %d", resp.StatusCode)
		}
		select {
		case <-ctx.Done():
			t.Fatal("relay did not acknowledge the Accounts outbox")
		case <-ticker.C:
		}
	}
}
