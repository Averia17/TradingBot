package tests

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_signing"
)

func TestJupiterPostgresBudget(t *testing.T) {
	dsn := fixtureJournalURL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if budget, err := jupiter_signing.OpenPostgresBudget(ctx, dsn); err == nil {
		budget.Close()
		t.Fatal("opened an unprovisioned signer budget")
	}
	if err := jupiter_signing.MigratePostgresBudget(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	budget, err := jupiter_signing.OpenPostgresBudget(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer budget.Close()
	limits := jupiter_signing.AutomationBudget{
		MaximumTrades: 1, MaximumInputAmountByMint: map[string]string{usdcMint: "100000000"}, MaximumTotalFeeLamports: "2000000",
	}
	first := jupiter_signing.BudgetCharge{
		PolicySHA256: strings.Repeat("1", 64), CandidateSHA256: strings.Repeat("2", 64),
		IntentID: "00000000-0000-4000-8000-000000000001", ReservationID: "00000000-0000-4000-9000-000000000001",
		InputMint: usdcMint, InputAmount: "100000000", FeeLamports: "2000000",
	}
	second := first
	second.IntentID = "00000000-0000-4000-8000-000000000002"
	second.ReservationID = "00000000-0000-4000-9000-000000000002"
	charges := make(chan jupiter_signing.BudgetCharge, 2)
	results := make(chan error, 2)
	start := make(chan struct{})
	for _, candidate := range []jupiter_signing.BudgetCharge{first, second} {
		go func() {
			<-start
			err := budget.Charge(ctx, limits, candidate)
			if err == nil {
				charges <- candidate
			}
			results <- err
		}()
	}
	close(start)
	var accepted, exhausted int
	for range 2 {
		switch err := <-results; {
		case err == nil:
			accepted++
		case errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted):
			exhausted++
		default:
			t.Fatal(err)
		}
	}
	if accepted != 1 || exhausted != 1 {
		t.Fatalf("concurrent lifetime budget outcomes: accepted=%d exhausted=%d", accepted, exhausted)
	}
	winner := <-charges
	other := second
	if winner == second {
		other = first
	}
	budget.Close()
	if err := jupiter_signing.MigratePostgresBudget(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	reopened, err := jupiter_signing.OpenPostgresBudget(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.Charge(ctx, limits, winner); err != nil {
		t.Fatalf("exact retry after restarting: %v", err)
	}
	if err := reopened.Charge(ctx, limits, other); !errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted) {
		t.Fatalf("budget after restarting: %v", err)
	}
	intentCollision, reservationCollision := other, other
	intentCollision.PolicySHA256, intentCollision.IntentID = strings.Repeat("3", 64), winner.IntentID
	reservationCollision.PolicySHA256, reservationCollision.ReservationID = strings.Repeat("3", 64), winner.ReservationID
	for _, collision := range []jupiter_signing.BudgetCharge{intentCollision, reservationCollision} {
		if err := reopened.Charge(ctx, limits, collision); err != jupiter_signing.ErrAutomationBudget {
			t.Fatalf("different request reused a charged ID: %v", err)
		}
	}
	unlimited := jupiter_signing.AutomationBudget{
		UnlimitedTrades: true, MaximumInputAmountByMint: map[string]string{usdcMint: "10", nvdaMint: "10"}, MaximumTotalFeeLamports: "10",
	}
	unlimitedCharge := func(id int, mint, input, fee string) jupiter_signing.BudgetCharge {
		candidate := first
		candidate.PolicySHA256 = strings.Repeat("4", 64)
		candidate.IntentID = fmt.Sprintf("00000000-0000-4000-8000-%012x", id)
		candidate.ReservationID = fmt.Sprintf("00000000-0000-4000-9000-%012x", id)
		candidate.InputMint, candidate.InputAmount, candidate.FeeLamports = mint, input, fee
		return candidate
	}
	for i := 3; i <= 5; i++ {
		if err := reopened.Charge(ctx, unlimited, unlimitedCharge(i, usdcMint, "3", "3")); err != nil {
			t.Fatalf("trade %d with unlimited count: %v", i, err)
		}
	}
	if err := reopened.Charge(ctx, unlimited, unlimitedCharge(5, usdcMint, "3", "3")); err != nil {
		t.Fatalf("unlimited policy exact retry: %v", err)
	}
	for _, denied := range []jupiter_signing.BudgetCharge{
		unlimitedCharge(6, usdcMint, "2", "1"),
		unlimitedCharge(7, nvdaMint, "1", "2"),
	} {
		if err := reopened.Charge(ctx, unlimited, denied); err != jupiter_signing.ErrAutomationBudgetExhausted {
			t.Fatalf("unlimited policy economic limit: %v", err)
		}
	}
	walletOnly := jupiter_signing.AutomationBudget{WalletBalanceOnly: true}
	for i := 8; i <= 10; i++ {
		charge := unlimitedCharge(i, usdcMint, "12000000000", "5000")
		charge.PolicySHA256 = strings.Repeat("5", 64)
		if err := reopened.Charge(ctx, walletOnly, charge); err != nil {
			t.Fatalf("wallet-funded trade %d: %v", i, err)
		}
		if err := reopened.Charge(ctx, walletOnly, charge); err != nil {
			t.Fatalf("wallet-funded exact retry %d: %v", i, err)
		}
		charge.InputAmount = "1"
		if err := reopened.Charge(ctx, walletOnly, charge); !errors.Is(err, jupiter_signing.ErrAutomationBudget) {
			t.Fatalf("wallet-funded trade %d accepted different terms for the same ID: %v", i, err)
		}
	}
}
