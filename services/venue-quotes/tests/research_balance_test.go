package tests

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
)

func TestResearchJobUsesFreshWalletCashAndReservations(t *testing.T) {
	now := time.Date(2026, 12, 7, 18, 30, 0, 0, time.UTC)
	root := t.TempDir()
	write := func(name string, value any) jupiter_autotrade.ResearchReference {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), raw, 0600); err != nil {
			t.Fatal(err)
		}
		return jupiter_autotrade.ResearchReference{Ref: name, SHA256: fmt.Sprintf("%x", sha256.Sum256(raw))}
	}
	const security = "fixture-nvda"
	const instrument = jupiter_autotrade.ResearchInstrumentID
	registry := write("registry.json", map[string]any{
		"schema_version": "0.1", "universe_provider": "fixture", "entries": []map[string]any{{
			"symbol": "NVDA", "security_id": security, "available_at": now, "effective_at": now,
			"record_providers": []string{"fixture"},
			"instrument":       map[string]any{"instrument_id": instrument, "registry_version": "fixture-v1", "decimals": 8},
		}},
	})
	archive := write("market.json", map[string]any{
		"schema_version": "0.2", "source_mode": "local_archive", "records": []map[string]any{{
			"kind": "bar", "symbol": "NVDA", "provider": "fixture", "record_id": "bar", "revision": 1,
			"event_time": now, "available_at": now, "ingested_at": now,
			"payload": map[string]any{"price_usd": "100", "security_id": security},
		}},
	})
	config := jupiter_autotrade.ResearchConfig{ArchiveRoot: root, DataManifest: archive, IdentityRegistry: registry,
		InstrumentID: instrument, SecurityID: security, PolicyVersion: "fixture-v1", MaxPositionPct: "1",
		MaxMarkAge: time.Minute, MaxArchiveAge: time.Hour}
	wallet := jupiter_autotrade.ResearchSnapshot{Owner: "So11111111111111111111111111111111111111112",
		SnapshotSHA256: strings.Repeat("a", 64), AsOf: now, Slot: now, MarkObservedAt: now,
		USDC: 89_776_119, ReservedUSDC: 10_000_000, USDCUSD: "0.999999999", MarkUSD: "100"}
	first, err := jupiter_autotrade.BuildResearchJob(config, wallet)
	if err != nil {
		t.Fatal(err)
	}
	if got := first.Request.Portfolio; got.Cash != "89.77611891" || got.ReservedCash != "9.99999999" {
		t.Fatalf("incorrect wallet cash or reservation: %+v", got)
	}
	submitted, err := json.Marshal(first.Request)
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || r.URL.Path != "/v1/research/jobs" || !bytes.Equal(body, submitted) {
			t.Errorf("unexpected research request: %s %s, %v", r.Method, r.URL.Path, err)
			http.Error(w, "unexpected research request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job_id": first.ID, "status": "queued", "created_at": now, "request": first.Request,
		})
	}))
	t.Cleanup(api.Close)
	source, err := jupiter_autotrade.NewResearchSource(api.URL, strings.Repeat("b", 64))
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Start(t.Context(), first); err != nil {
		t.Fatalf("submit wallet-funded research job: %v", err)
	}
	wallet.USDC += 20_000_000
	wallet.Slot = now.Add(time.Second)
	wallet.AsOf = wallet.Slot
	second, err := jupiter_autotrade.BuildResearchJob(config, wallet)
	if err != nil || second.Request.Portfolio.Cash != "109.77611889" || second.Request.Portfolio.ID == first.Request.Portfolio.ID {
		t.Fatalf("deposit did not change next research snapshot: %+v, %v", second.Request.Portfolio, err)
	}
	wallet.ReservedUSDC = wallet.USDC + 1
	if _, err := jupiter_autotrade.BuildResearchJob(config, wallet); err == nil {
		t.Fatal("accepted reservations that exceed the wallet balance")
	}
}
