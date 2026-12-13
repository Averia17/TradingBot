package tests

import (
	"encoding/base64"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/hyperliquid_adapter"
	"tradingbot/short-execution/internal/journal"
)

const (
	fixturePhantom = "0x1111111111111111111111111111111111111111"
	fixtureOrderID = uint64(9007199254740997)
	fixtureTradeID = uint64(9007199254741001)
)

func TestHyperliquidAdapterDurableHTTP(t *testing.T) {
	for _, testcase := range []struct {
		name, remaining, filled string
		lostReceipt             bool
	}{
		{name: "full_fill", remaining: "0", filled: "1"},
		{name: "partial_ioc_fill", remaining: "0.6", filled: "0.4"},
		{name: "missing_order_receipt_stays_unknown", remaining: "0", filled: "1", lostReceipt: true},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			dsn := shortDatabase(t)
			mock, client := newHyperliquidFixture(t, testcase.remaining, testcase.filled, testcase.lostReceipt)
			config := hyperliquid_adapter.Config{
				PhantomAddress: fixturePhantom, AgentAddress: strings.ToLower(sdkFixtureAgent),
				MaxCollateralUSDC: "200", MaxLeverage: 1, MaxTakerFeeBPS: 10, MinLiquidationBufferBPS: 1000,
				Markets: map[string]hyperliquid_adapter.Market{"NVDA": {AssetID: 110002, MaxQuantity: "1"}},
			}
			if testcase.name == "partial_ioc_fill" {
				config.MaxCollateralUSDC = ""
				config.Markets["NVDA"] = hyperliquid_adapter.Market{AssetID: 110002}
			}
			venue, err := hyperliquid_adapter.New(t.Context(), config, client)
			if err != nil {
				t.Fatal(err)
			}
			server := startShortHTTP(t, true, venue, openShortStore(t, dsn))
			intent := testIntentFromSignal(t)
			const base, path = "/v1/shorts", "/v1/shorts/intent-1"
			prepared := decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, server, http.MethodPost, base,
				shortHTTPToken, shortJSON(t, intent), http.StatusCreated))
			if prepared.Status != journal.Prepared || mock.broadcasts.Load() != 0 {
				t.Fatalf("incorrect prepared attempt: %+v", prepared)
			}
			plan := decodeShortHTTP[execution.Prepared](t, prepared.Prepared)
			if price := execution.Amount(plan.LiquidationPriceUSD); price == nil || price.Cmp(execution.Amount("290")) < 0 {
				t.Fatalf("missing isolated short liquidation estimate: %s", plan.LiquidationPriceUSD)
			}
			signed := signHyperliquidFixture(t, config, plan)
			raw, err := base64.StdEncoding.Strict().DecodeString(signed)
			if err != nil {
				t.Fatal(err)
			}
			submitted := decodeShortHTTP[journal.Entry](t, shortSubmit(t, server, path, signed, http.StatusAccepted))
			wantStatus, wantOrderID := journal.Submitted, strconv.FormatUint(fixtureOrderID, 10)
			if testcase.lostReceipt {
				wantStatus, wantOrderID = journal.Unknown, ""
			}
			if submitted.Status != wantStatus || submitted.OrderID != wantOrderID || submitted.Signature != execution.Digest(raw) ||
				submitted.SignedHash != execution.Digest(raw) || mock.broadcasts.Load() != 1 || len(submitted.Evidence) != 0 {
				t.Fatalf("unexpected durable order acknowledgement: %+v", submitted)
			}
			// Reload the journal through a separate connection before reconciling.
			venue, err = hyperliquid_adapter.New(t.Context(), config, client)
			if err != nil {
				t.Fatal(err)
			}
			server = startShortHTTP(t, true, venue, openShortStore(t, dsn))
			replay := decodeShortHTTP[journal.Entry](t, shortSubmit(t, server, path, signed, http.StatusOK))
			if replay.Status != wantStatus || replay.OrderID != wantOrderID || mock.broadcasts.Load() != 1 {
				t.Fatalf("journal replay resent or lost the order: %+v", replay)
			}
			reconcile := func(httpStatus int) journal.Entry {
				return decodeShortHTTP[journal.Entry](t, shortHTTPRequest(t, server, http.MethodPost, path+"/reconcile",
					shortHTTPToken, nil, httpStatus))
			}
			if pending := reconcile(http.StatusAccepted); pending.Status != wantStatus || len(pending.Evidence) != 0 {
				t.Fatalf("order finalized before indexed fills arrived: %+v", pending)
			}
			mock.indexed.Store(true)
			if testcase.lostReceipt {
				pending := reconcile(http.StatusAccepted)
				if pending.Status != journal.Unknown || pending.OrderID != "" || mock.statusLookups.Load() != 0 {
					t.Fatalf("an unattributable IOC was guessed from account activity: %+v", pending)
				}
				intent.ID = "intent-2"
				requireShortError(t, shortHTTPRequest(t, server, http.MethodPost, base, shortHTTPToken, shortJSON(t, intent), http.StatusConflict), "intent_conflict")
				return
			}
			settled := reconcile(http.StatusOK)
			result := decodeShortHTTP[execution.Reconciliation](t, settled.Evidence)
			wantFill := execution.Fill{ID: strconv.FormatUint(fixtureTradeID, 10), Quantity: testcase.filled, PriceUSD: "153", FeeUSDC: "0.05"}
			if settled.Status != journal.Finalized || settled.OrderID != wantOrderID || result.Signature != submitted.Signature ||
				!result.Finalized || result.Failed || len(result.Fills) != 1 || result.Fills[0] != wantFill || mock.statusLookups.Load() != 2 {
				t.Fatalf("unexpected durable fill: %+v (%+v)", settled, result)
			}
		})
	}
}

func signHyperliquidFixture(t *testing.T, config hyperliquid_adapter.Config, plan execution.Prepared) string {
	t.Helper()
	dir := t.TempDir()
	policyPath, keyPath := filepath.Join(dir, "policy.json"), filepath.Join(dir, "api-wallet.hex")
	policy := hyperliquid_adapter.LiveConfig{Adapter: "hyperliquid", AutomationApproved: true, Hyperliquid: config}
	if err := os.WriteFile(policyPath, shortJSON(t, policy), 0600); err != nil {
		t.Fatal(err)
	}
	// Published unit test key corresponding to sdkFixtureAgent.
	if err := os.WriteFile(keyPath, []byte(strings.Repeat("0", 63)+"1"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "run", "-mod=readonly", "./cmd/short-sign",
		"--config", policyPath, "--approve-message-sha256", plan.MessageSHA256)
	cmd.Dir = ".."
	cmd.Env = append(os.Environ(), "TRADINGBOT_SHORTS_ENABLED=true", "TRADINGBOT_HYPERLIQUID_AGENT_KEY_FILE="+keyPath)
	cmd.Stdin = strings.NewReader(string(shortJSON(t, plan)))
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("separate signer refused the test order (%v): %s", err, raw)
	}
	result := decodeShortHTTP[struct {
		Signed string `json:"signed_transaction_base64"`
	}](t, raw)
	if result.Signed == "" {
		t.Fatal("separate signer returned no signed action")
	}
	return result.Signed
}
