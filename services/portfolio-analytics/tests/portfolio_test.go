package tests

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"

	"tradingbot/portfolio-analytics/internal/analytics"
)

func TestPortfolio_UnknownReserve(t *testing.T) {
	cfg := setupService(t, true)
	run := cfg.start(t)
	events := scenario(cfg.account, time.Now().UTC().Add(-4*time.Hour))
	checkStatus(t, run, "/healthz", http.StatusServiceUnavailable)
	cfg.publishEvents(t, events[:4])
	cfg.publish(t, analytics.HeadTopic, head(cfg.account, 4))
	unknown, _ := run.waitReport(t, func(r analytics.Report) bool { return r.AccountVersion == 4 && r.AccountStatus == "current" })
	if unknown.ReservedCashUSD != "121.00000000" || unknown.FreeCashUSD != "802" {
		t.Fatalf("UNKNOWN order cash = %s reserved, %s free", unknown.ReservedCashUSD, unknown.FreeCashUSD)
	}
	checkStatus(t, run, "/healthz", http.StatusNoContent)
}

func TestPortfolio_ReorderedEvents(t *testing.T) {
	cfg := setupService(t, true)
	run := cfg.start(t)
	events := scenario(cfg.account, time.Now().UTC().Add(-8*time.Hour))
	cfg.publishEvents(t, []analytics.AccountEvent{events[0], events[6]})
	cfg.publish(t, analytics.HeadTopic, head(cfg.account, 7))
	gap, raw := run.waitReport(t, func(r analytics.Report) bool { return r.AccountVersion == 1 && r.AccountStatus == "gap" })
	if gap.Status != "stale" || gap.NAVUSD != nil || gap.Performance.PnLUSD != nil {
		t.Fatalf("incomplete account head yielded valuation: %+v", gap)
	}
	checkReportSchema(t, reportSchema(t), raw)
	run.stop()
	if run.err != nil {
		t.Fatal(run.err)
	}

	run = cfg.start(t)
	cfg.publishEvents(t, events[1:6])
	cfg.publish(t, analytics.HeadTopic, head(cfg.account, 7))
	incomplete, _ := run.waitReport(t, func(r analytics.Report) bool { return r.AccountVersion == 7 && r.AccountStatus == "current" })
	if incomplete.CashUSD != "947.5" || incomplete.Status != "incomplete" || incomplete.NAVUSD != nil ||
		len(incomplete.Positions) != 1 || incomplete.Positions[0].Status != "mark_missing" {
		t.Fatalf("recovered portfolio = %+v", incomplete)
	}
}

func TestPortfolio_ValuationSuccess(t *testing.T) {
	cfg := setupService(t, true)
	run := cfg.start(t)
	day := time.Now().UTC().Truncate(24 * time.Hour)
	start := day.AddDate(0, 0, -2).Add(14 * time.Hour)
	cfg.publishEvents(t, scenario(cfg.account, start))
	cfg.publish(t, analytics.HeadTopic, head(cfg.account, 7))
	publishValuations(t, cfg, valuationRecords(t, cfg.account, day, start))
	report, raw := run.waitReport(t, func(r analytics.Report) bool {
		return r.Status == "complete" && r.Performance.OperatingStatus == "complete" && r.Performance.BenchmarkStatus == "complete"
	})
	checkReportSchema(t, reportSchema(t), raw)
	if report.ReportID == "" || report.AccountID != cfg.account || report.AccountVersion != 7 || report.FreeCashUSD != "947.5" ||
		len(report.Positions) != 1 || report.Positions[0].QuantityRaw != "3" || report.Positions[0].BasisUSD != "57.75" ||
		report.Performance.Period != "7d" || report.Performance.Status != "complete" || report.Performance.Observations != 3 {
		t.Fatalf("completed portfolio = %+v", report)
	}
	for _, decimal := range []struct {
		got  *string
		want string
	}{
		{report.NAVUSD, "1013.5"}, {report.RealizedPnLUSD, "5.25"}, {report.UnrealizedPnLUSD, "8.25"},
		{report.Performance.ReturnPct, "1.35"}, {report.Performance.BenchmarkReturnPct, "1"},
		{report.Performance.ExecutionFeesUSD, "1.5"}, {report.Performance.OperatingPnLUSD, "12.5"},
		{report.Performance.OperatingExcessPctPoints, "0.25"}, {report.Performance.MaxDrawdownPct, "0"},
	} {
		if decimal.got == nil || *decimal.got != decimal.want {
			t.Errorf("report misses decimal %s: %s", decimal.want, raw)
		}
	}
}

func TestPortfolio_ClosedPositionHistory(t *testing.T) {
	cfg := setupService(t, true)
	run := cfg.start(t)
	day := time.Now().UTC().Truncate(24 * time.Hour)
	start := day.AddDate(0, 0, -2).Add(14 * time.Hour)
	events := scenario(cfg.account, start)
	events[5].Position.ReservedQuantityRaw = "4"
	close := &events[6]
	close.RecordedAt = close.RecordedAt.AddDate(0, 0, 1)
	close.Fill.ObservedAt = close.RecordedAt.Add(-time.Minute)
	close.Fill.QuantityRaw = "4"
	close.Position.QuantityRaw = "0"
	cfg.publishEvents(t, events)
	cfg.publish(t, analytics.HeadTopic, head(cfg.account, 7))
	publishValuations(t, cfg, valuationRecords(t, cfg.account, day, start))

	report, raw := run.waitReport(t, func(r analytics.Report) bool {
		return r.AccountVersion == 7 && r.Performance.BenchmarkStatus == "complete"
	})
	if report.Status != "complete" || len(report.Positions) != 0 || report.NAVUSD == nil || *report.NAVUSD != "947.5" ||
		report.Performance.Status != "complete" || report.Performance.Observations != 3 ||
		report.Performance.MaxDrawdownPct == nil || *report.Performance.MaxDrawdownPct == "0" {
		t.Fatalf("closed position did not contribute to historical NAV: %s", raw)
	}
}

func TestValuationArchive_Batches(t *testing.T) {
	cfg := setupService(t, true)
	binary := filepath.Join(t.TempDir(), "portfolio-analytics.exe")
	buildCtx, cancelBuild := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancelBuild()
	build := exec.CommandContext(buildCtx, filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-mod=readonly", "-o", binary, "./cmd/portfolio-analytics")
	build.Dir = ".."
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build valuation archive publisher: %v\n%s", err, output)
	}

	day := time.Now().UTC().Truncate(24 * time.Hour)
	mark := valuationRecords(t, cfg.account, day, day.AddDate(0, 0, -2))[0]
	rows := make([]analytics.Valuation, 300)
	for i := range rows {
		rows[i] = mark
		rows[i].ID = fmt.Sprintf("archive-%d", i)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	publish := func(path string) ([]byte, error) {
		command := exec.CommandContext(ctx, binary, "--publish-valuation", path)
		command.Env = append(os.Environ(),
			"TRADINGBOT_ANALYTICS_ACCOUNT_ID="+cfg.account,
			"TRADINGBOT_ANALYTICS_BROKERS="+strings.Join(cfg.brokers, ","))
		return command.CombinedOutput()
	}
	start := valuationEndOffset(t, ctx, cfg)
	path, raw := valuationArchive(t, rows)
	output, err := publish(path)
	if err != nil || !bytes.Contains(output, fmt.Appendf(nil, "count=%d sha256=%x", len(rows), sha256.Sum256(raw))) {
		t.Fatalf("publish archive across batches: %v\n%s", err, output)
	}
	if published := valuationEndOffset(t, ctx, cfg) - start; published != int64(len(rows)) {
		t.Fatalf("Kafka received %d records, want %d", published, len(rows))
	}

	path, _ = valuationArchive(t, append(rows, rows[0]))
	output, err = publish(path)
	if err == nil || !bytes.Contains(output, fmt.Appendf(nil, "invalid or repeated valuation record at index %d", len(rows))) {
		t.Fatalf("publish archive with duplicate in final batch: %v\n%s", err, output)
	}
	if published := valuationEndOffset(t, ctx, cfg) - start; published != int64(len(rows)) {
		t.Fatalf("rejected archive changed Kafka record count to %d", published)
	}
}

func valuationEndOffset(t *testing.T, ctx context.Context, cfg service) int64 {
	t.Helper()
	request := kmsg.NewPtrListOffsetsRequest()
	topic := kmsg.NewListOffsetsRequestTopic()
	topic.Topic = analytics.ValuationTopic
	partition := kmsg.NewListOffsetsRequestTopicPartition()
	partition.Timestamp = -1
	topic.Partitions = append(topic.Partitions, partition)
	request.Topics = append(request.Topics, topic)
	response, err := request.RequestWith(ctx, cfg.client)
	if err != nil || len(response.Topics) != 1 || len(response.Topics[0].Partitions) != 1 {
		t.Fatalf("list valuation offset: %v", err)
	}
	end := response.Topics[0].Partitions[0]
	if err := kerr.ErrorForCode(end.ErrorCode); err != nil {
		t.Fatalf("list valuation partition offset: %v", err)
	}
	return end.Offset
}

func TestPortfolio_RequestError(t *testing.T) {
	run := setupService(t, false).start(t)
	for _, tt := range []struct {
		name, path string
		status     int
	}{
		{"empty_account", "/v1/portfolio", http.StatusServiceUnavailable},
		{"empty_period", "/v1/portfolio?period=", http.StatusBadRequest},
		{"invalid_period", "/v1/portfolio?period=3d", http.StatusBadRequest},
		{"duplicate_period", "/v1/portfolio?period=7d&period=30d", http.StatusBadRequest},
		{"unknown_parameter", "/v1/portfolio?account=other", http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) { checkStatus(t, run, tt.path, tt.status) })
	}
}

func TestPortfolio_ConflictingRecord(t *testing.T) {
	cfg := setupService(t, true)
	run := cfg.start(t)
	event := scenario(cfg.account, time.Now().UTC().Add(-time.Hour))[0]
	cfg.publish(t, analytics.AccountTopic, event)
	cfg.publish(t, analytics.HeadTopic, head(cfg.account, 1))
	run.waitReport(t, func(r analytics.Report) bool { return r.AccountStatus == "current" && r.AccountVersion == 1 })

	event.CashUSD = "1001"
	cfg.publish(t, analytics.AccountTopic, event)
	if err := waitRejectedRecord(t, run); !errors.Is(err, analytics.ErrConflict) {
		t.Fatalf("consumer rejected duplicate with %v", err)
	}
	checkStatus(t, run, "/healthz", http.StatusServiceUnavailable)
	retained, _ := run.waitReport(t, func(r analytics.Report) bool { return r.AccountVersion == 1 })
	if retained.CashUSD != "1000" || retained.NAVUSD != nil {
		t.Fatalf("conflicting Kafka event changed the portfolio: %+v", retained)
	}
}

func TestPortfolio_RejectedBatchSuffix(t *testing.T) {
	cfg := setupService(t, true)
	events := scenario(cfg.account, time.Now().UTC().Add(-4*time.Hour))
	conflict := events[0]
	conflict.CashUSD = "1001"
	var records []*kgo.Record
	for _, event := range []analytics.AccountEvent{events[0], conflict, events[1]} {
		raw, err := json.Marshal(event)
		if err != nil {
			t.Fatal(err)
		}
		records = append(records, &kgo.Record{Topic: analytics.AccountTopic, Key: []byte(cfg.account), Value: raw})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := cfg.client.ProduceSync(ctx, records...).FirstErr(); err != nil {
		t.Fatal(err)
	}

	run := cfg.start(t)
	if err := waitRejectedRecord(t, run); !errors.Is(err, analytics.ErrConflict) {
		t.Fatalf("consumer rejected batch suffix with %v", err)
	}
	run.stop()

	run = cfg.start(t)
	if err := waitRejectedRecord(t, run); !errors.Is(err, analytics.ErrConflict) {
		t.Fatalf("consumer restart skipped the conflicting record: %v", err)
	}
	retained, _ := run.waitReport(t, func(r analytics.Report) bool { return r.AccountVersion == 1 })
	if retained.CashUSD != "1000" || retained.ReservedCashUSD != "0" {
		t.Fatalf("rejected batch changed the portfolio after version 1: %+v", retained)
	}
}

func TestPortfolio_InvalidReserve(t *testing.T) {
	cfg := setupService(t, true)
	run := cfg.start(t)
	events := scenario(cfg.account, time.Now().UTC().Add(-4*time.Hour))
	cfg.publishEvents(t, events[:3])
	cfg.publish(t, analytics.HeadTopic, head(cfg.account, 3))
	run.waitReport(t, func(r analytics.Report) bool { return r.AccountStatus == "current" && r.AccountVersion == 3 })

	invalid := events[3]
	invalid.ReservedCashUSD = "120.99999999"
	cfg.publish(t, analytics.AccountTopic, invalid)
	if err := waitRejectedRecord(t, run); err == nil {
		t.Fatal("consumer accepted an UNKNOWN event that changed the reserve")
	}
	retained, _ := run.waitReport(t, func(r analytics.Report) bool { return r.AccountVersion == 3 })
	if retained.ReservedCashUSD != "121" || retained.NAVUSD != nil {
		t.Fatalf("invalid UNKNOWN event changed the portfolio: %+v", retained)
	}
}

func waitRejectedRecord(t *testing.T, run *instance) error {
	t.Helper()
	select {
	case <-run.done:
		return run.err
	case <-time.After(15 * time.Second):
		t.Fatal("consumer did not reject invalid Kafka record")
		return nil
	}
}

func checkStatus(t *testing.T, run *instance, path string, want int) {
	t.Helper()
	if status, raw := run.get(t, path); status != want {
		t.Fatalf("GET %s returned HTTP %d, want %d: %s", path, status, want, raw)
	}
}

func head(account string, version int64) analytics.AccountHead {
	return analytics.AccountHead{Version: analytics.WireVersion, AccountID: account, AccountVersion: version, ObservedAt: time.Now().UTC()}
}

func publishValuations(t *testing.T, cfg service, rows []analytics.Valuation) {
	t.Helper()
	path, _ := valuationArchive(t, rows)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if count, digest, err := analytics.PublishArchive(ctx, cfg.brokers, cfg.account, path); err != nil || count != len(rows) || len(digest) != 64 {
		t.Fatalf("publish valuation archive: count=%d, digest=%q, error=%v", count, digest, err)
	}
}

func valuationArchive(t *testing.T, rows []analytics.Valuation) (string, []byte) {
	t.Helper()
	raw, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "valuations.json")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return path, raw
}

func reportSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	file, err := os.Open("testdata/paper-portfolio-report.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	schema, err := jsonschema.UnmarshalJSON(file)
	if err != nil {
		t.Fatal(err)
	}
	const uri = "https://tradingbot.local/contracts/paper-portfolio-report.schema.json"
	compiler := jsonschema.NewCompiler()
	compiler.AssertFormat()
	if err := compiler.AddResource(uri, schema); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile(uri)
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

func checkReportSchema(t *testing.T, schema *jsonschema.Schema, raw []byte) {
	t.Helper()
	value, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := schema.Validate(value); err != nil {
		t.Fatal(err)
	}
}
