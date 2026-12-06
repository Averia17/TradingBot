package tests

import (
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/twmb/franz-go/pkg/kgo"
)

func TestOperationalAlertDelivery(t *testing.T) {
	ctx := t.Context()
	brokers, client := connectKafka(t, ctx, false)
	const topic = "tradingbot.operations.alert.v1"
	group := "operational-alert-" + strings.ToLower(rand.Text())
	start := startOffset(t, ctx, client, topic, group)
	id := fmt.Sprintf("%x", sha256.Sum256([]byte("jupiter-autotrade\nexecution_fee_limit\nslot-20261206T1500Z")))
	event := []byte(`{"schema_version":"1","source":"jupiter-autotrade","code":"execution_fee_limit","reference":"slot-20261206T1500Z"}`)
	bot, _ := telegramDelivery(t, http.StatusOK, "", "jupiter-autotrade", "execution_fee_limit", "slot-20261206T1500Z")
	record := &kgo.Record{Topic: topic, Key: []byte(id), Value: event}
	if err := client.ProduceSync(ctx, record).FirstErr(); err != nil || record.Offset != start {
		t.Fatalf("publish alert at offset %d: %v", start, err)
	}
	startConsumer(t, ctx, brokers, topic, group, bot)
	waitForCommit(t, ctx, client, topic, group, record.Offset+1)
}
