//go:build windows

package tests

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"tradingbot/venue-quotes/internal/jupiter_signing"
)

func TestLocalAutomationBudget(t *testing.T) {
	limits := jupiter_signing.AutomationBudget{
		MaximumTrades: 2, MaximumInputAmountByMint: map[string]string{usdcMint: "10", nvdaMint: "20"},
		MaximumTotalFeeLamports: "11000",
	}
	charge := func(policy string, n int, mint, input, fee string) jupiter_signing.BudgetCharge {
		return jupiter_signing.BudgetCharge{
			PolicySHA256: strings.Repeat(policy, 64), CandidateSHA256: fmt.Sprintf("%064x", n),
			IntentID: fmt.Sprintf("00000000-0000-4000-8000-%012x", n), ReservationID: fmt.Sprintf("00000000-0000-4000-9000-%012x", n),
			InputMint: mint, InputAmount: input, FeeLamports: fee,
		}
	}
	initialize := func(t *testing.T) string {
		t.Helper()
		vault := t.TempDir()
		if _, err := jupiter_signing.OpenLocalBudget(t.Context(), vault); !errors.Is(err, jupiter_signing.ErrAutomationBudget) {
			t.Fatalf("missing journal opened: %v", err)
		}
		if err := jupiter_signing.InitLocalBudget(vault); err != nil {
			t.Fatal(err)
		}
		return vault
	}
	open := func(t *testing.T, vault string) *jupiter_signing.LocalBudget {
		t.Helper()
		journal, err := jupiter_signing.OpenLocalBudget(t.Context(), vault)
		if err != nil {
			t.Fatal(err)
		}
		return journal
	}
	check := func(t *testing.T, budget *jupiter_signing.LocalBudget, requested jupiter_signing.BudgetCharge, want error) {
		t.Helper()
		if err := budget.Charge(t.Context(), limits, requested); !errors.Is(err, want) {
			t.Fatalf("charge %s = %v, want %v", requested.IntentID, err, want)
		}
	}
	t.Run("persistent_exact_retry_and_policy_reselection", func(t *testing.T) {
		vault := initialize(t)
		first := charge("a", 1, usdcMint, "9", "5000")
		check(t, open(t, vault), first, nil)
		if err := jupiter_signing.InitLocalBudget(vault); err == nil {
			t.Fatal("existing journal was initialized again")
		}
		check(t, open(t, vault), first, nil)
		conflict := first
		conflict.CandidateSHA256 = strings.Repeat("d", 64)
		check(t, open(t, vault), conflict, jupiter_signing.ErrAutomationBudget)
		check(t, open(t, vault), charge("a", 2, usdcMint, "2", "5000"), jupiter_signing.ErrAutomationBudgetExhausted)
		check(t, open(t, vault), charge("a", 3, nvdaMint, "19", "6001"), jupiter_signing.ErrAutomationBudgetExhausted)
		check(t, open(t, vault), charge("a", 4, nvdaMint, "20", "6000"), nil)
		check(t, open(t, vault), charge("b", 5, usdcMint, "10", "11000"), nil)
		check(t, open(t, vault), charge("a", 6, usdcMint, "1", "1"), jupiter_signing.ErrAutomationBudgetExhausted)
		check(t, open(t, vault), first, nil)
	})
	t.Run("concurrent_trade_count", func(t *testing.T) {
		vault := initialize(t)
		first, second := open(t, vault), open(t, vault)
		oneTrade := limits
		oneTrade.MaximumTrades = 1
		results := make(chan error, 2)
		var group sync.WaitGroup
		for i, ledger := range []*jupiter_signing.LocalBudget{first, second} {
			group.Go(func() { results <- ledger.Charge(t.Context(), oneTrade, charge("a", i+1, usdcMint, "3", "5000")) })
		}
		group.Wait()
		count := 0
		for range 2 {
			if err := <-results; err == nil {
				count++
			} else if !errors.Is(err, jupiter_signing.ErrAutomationBudget) {
				t.Fatal(err)
			}
		}
		if count != 1 {
			t.Fatalf("authorized %d trades against limit 1", count)
		}
	})
	t.Run("partial_record_refused", func(t *testing.T) {
		vault := initialize(t)
		ledger := open(t, vault)
		check(t, ledger, charge("a", 1, usdcMint, "9", "5000"), nil)
		file, err := os.OpenFile(filepath.Join(vault, "automation_budget.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = file.WriteString("{\"policy_sha256\":")
		closeErr := file.Close()
		if err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
		if _, err := jupiter_signing.OpenLocalBudget(t.Context(), vault); !errors.Is(err, jupiter_signing.ErrAutomationBudget) {
			t.Fatalf("corrupt journal opened: %v", err)
		}
		check(t, ledger, charge("a", 2, usdcMint, "1", "5000"), jupiter_signing.ErrAutomationBudget)
	})
	t.Run("missing_previously_initialized_journal_refused", func(t *testing.T) {
		vault := initialize(t)
		ledger := open(t, vault)
		check(t, ledger, charge("a", 1, usdcMint, "9", "5000"), nil)
		if err := os.Remove(filepath.Join(vault, "automation_budget.jsonl")); err != nil {
			t.Fatal(err)
		}
		if _, err := jupiter_signing.OpenLocalBudget(t.Context(), vault); !errors.Is(err, jupiter_signing.ErrAutomationBudget) {
			t.Fatalf("missing journal opened: %v", err)
		}
		if err := jupiter_signing.InitLocalBudget(vault); err == nil {
			t.Fatal("existing budget was reset after journal loss")
		}
	})
}
