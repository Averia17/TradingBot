package tests

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
)

func TestFollowUpArchiveUsesVisibleCloseAndIssuerEarnings(t *testing.T) {
	session := time.Date(2026, 12, 11, 21, 0, 0, 0, time.UTC)
	after := session.Add(-20 * time.Minute)
	_, root, profiles := shadowResearchJob(t, after, 0)
	config := profiles[0]
	read := func(name string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	pin := func(name string, document map[string]any) jupiter_autotrade.ResearchReference {
		t.Helper()
		data, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), data, 0600); err != nil {
			t.Fatal(err)
		}
		return jupiter_autotrade.ResearchReference{Ref: name, SHA256: fmt.Sprintf("%x", sha256.Sum256(data))}
	}
	archive := read(config.DataManifest.Ref)
	makeRow := func(kind, provider, id string, occurred, ingested time.Time, payload map[string]any) map[string]any {
		payload["security_id"] = "fixture-nvda"
		return map[string]any{
			"kind": kind, "provider": provider, "record_id": id, "symbol": "NVDA", "revision": 1,
			"event_time": occurred, "available_at": ingested, "ingested_at": ingested, "payload": payload,
		}
	}
	label := session.Add(-16 * time.Hour)
	closeRow := makeRow("bar", "yahoo-finance", "completed-daily-technical", label, session.Add(time.Minute),
		map[string]any{"currency": "USD", "event_time_basis": "daily_bar_label", "session_date": "2026-12-11", "close": "103.17"})
	closeRow["revision"] = 2
	wrongIssuer := makeRow("filing", "sec-edgar", "wrong-issuer", after.Add(time.Minute), after.Add(2*time.Minute),
		map[string]any{"form": "8-K", "items": "2.02", "cik": "0000000001"})
	periodic := makeRow("filing", "sec-edgar", "ordinary-filing", after.Add(time.Minute), after.Add(2*time.Minute),
		map[string]any{"form": "8-K", "items": "5.02", "cik": "0000320193"})
	earnings := makeRow("filing", "sec-edgar", "sec-earnings-fixture", after.Add(3*time.Minute), after.Add(5*time.Minute),
		map[string]any{"form": "8-K", "items": "2.02,9.01", "cik": "0000320193"})
	minuteEnd := after.Add(2 * time.Minute)
	minuteIngested := minuteEnd.Add(5 * time.Second)
	breakout := makeRow("bar", "yahoo-finance", "intraday-breakout", minuteEnd, minuteIngested,
		map[string]any{"currency": "USD", "event_time_basis": "completed_minute_end", "price_usd": "120.67099762",
			"previous_30m_high_usd": "120.65000153", "vwap_estimate_usd": "120.60746687"})
	archive["records"] = append(archive["records"].([]any), closeRow, wrongIssuer, periodic, earnings, breakout)
	config.DataManifest = pin(config.DataManifest.Ref, archive)

	closeBefore, err := jupiter_autotrade.FindFollowUpArchiveEvent(config, "session_close", after, session.Add(-time.Second))
	if err != nil || closeBefore != nil {
		t.Fatalf("premature close: %+v %v", closeBefore, err)
	}
	closeAfter, err := jupiter_autotrade.FindFollowUpArchiveEvent(config, "session_close", after, session.Add(2*time.Minute))
	if err != nil || closeAfter == nil || closeAfter.PriceUSD != "103.17" || !closeAfter.OccurredAt.Equal(session) || closeAfter.Revision != 2 {
		t.Fatalf("missing archived close: %+v %v", closeAfter, err)
	}
	earningsBefore, err := jupiter_autotrade.FindFollowUpArchiveEvent(config, "sec_earnings", after, after.Add(4*time.Minute))
	if err != nil || earningsBefore != nil {
		t.Fatalf("unpublished or unrelated earnings matched: %+v %v", earningsBefore, err)
	}
	earningsAfter, err := jupiter_autotrade.FindFollowUpArchiveEvent(config, "sec_earnings", after, after.Add(6*time.Minute))
	if err != nil || earningsAfter == nil || earningsAfter.RecordID != "sec-earnings-fixture" {
		t.Fatalf("missing issuer earnings: %+v %v", earningsAfter, err)
	}
	beforeBreakout, err := jupiter_autotrade.FindFollowUpArchiveEvent(config, jupiter_autotrade.IntradayBreakout, after, minuteEnd)
	if err != nil || beforeBreakout != nil {
		t.Fatalf("unpublished minute triggered research: %+v %v", beforeBreakout, err)
	}
	afterBreakout, err := jupiter_autotrade.FindFollowUpArchiveEvent(config, jupiter_autotrade.IntradayBreakout, after, minuteIngested)
	if err != nil || afterBreakout == nil || afterBreakout.PriceUSD != "120.67099762" || !afterBreakout.OccurredAt.Equal(minuteEnd) {
		t.Fatalf("missing NVDA minute event: %+v %v", afterBreakout, err)
	}
}
