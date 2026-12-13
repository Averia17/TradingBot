package jupiter_signing

import (
	"context"
	"errors"
	"fmt"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

// AutomationBudget records approved spends. Legacy policies also place limits
// on cumulative spending under one exact signature.
type AutomationBudget struct {
	MaximumTrades            uint32            `json:"maximum_trades"`
	UnlimitedTrades          bool              `json:"unlimited_trades,omitempty"`
	MaximumInputAmountByMint map[string]string `json:"maximum_input_amount_by_mint"`
	MaximumTotalFeeLamports  string            `json:"maximum_total_fee_lamports"`
	WalletBalanceOnly        bool              `json:"-"` // Derived from a verified version 5 policy.
}

func (budget AutomationBudget) valid() bool {
	if budget.WalletBalanceOnly {
		return budget.MaximumTrades == 0 && !budget.UnlimitedTrades && len(budget.MaximumInputAmountByMint) == 0 && budget.MaximumTotalFeeLamports == ""
	}
	if (budget.MaximumTrades == 0) != budget.UnlimitedTrades || budget.MaximumTrades > 10_000 ||
		len(budget.MaximumInputAmountByMint) == 0 || len(budget.MaximumInputAmountByMint) > 32 {
		return false
	}
	if _, ok := quotes.PositiveAmount(budget.MaximumTotalFeeLamports); !ok {
		return false
	}
	for mint, raw := range budget.MaximumInputAmountByMint {
		if _, ok := quotes.PositiveAmount(raw); !ok || !solana_balance.ValidAddress(mint) {
			return false
		}
	}
	return true
}

type budgetChargeCheck struct {
	requested       BudgetCharge
	availableInput  uint64
	availableFee    uint64
	availableTrades uint32
	countLimited    bool
	walletOnly      bool
	retry           bool
}

func newBudgetChargeCheck(limits AutomationBudget, requested BudgetCharge) budgetChargeCheck {
	input, _ := quotes.PositiveAmount(limits.MaximumInputAmountByMint[requested.InputMint])
	fee, _ := quotes.PositiveAmount(limits.MaximumTotalFeeLamports)
	return budgetChargeCheck{
		requested: requested, availableInput: input, availableFee: fee,
		availableTrades: limits.MaximumTrades, countLimited: !limits.UnlimitedTrades, walletOnly: limits.WalletBalanceOnly,
	}
}

func (check *budgetChargeCheck) apply(charge BudgetCharge) error {
	if charge.IntentID == check.requested.IntentID || charge.ReservationID == check.requested.ReservationID {
		if charge != check.requested {
			return ErrAutomationBudget
		}
		check.retry = true
	}
	if check.walletOnly || charge.PolicySHA256 != check.requested.PolicySHA256 {
		return nil
	}
	fee, _ := quotes.PositiveAmount(charge.FeeLamports)
	if fee > check.availableFee || (check.countLimited && check.availableTrades == 0) {
		return ErrAutomationBudget
	}
	check.availableFee -= fee
	if check.countLimited {
		check.availableTrades--
	}
	if charge.InputMint == check.requested.InputMint {
		input, _ := quotes.PositiveAmount(charge.InputAmount)
		if input > check.availableInput {
			return ErrAutomationBudget
		}
		check.availableInput -= input
	}
	return nil
}

func (check budgetChargeCheck) result() (bool, error) {
	if check.walletOnly {
		return check.retry, nil
	}
	input, _ := quotes.PositiveAmount(check.requested.InputAmount)
	fee, _ := quotes.PositiveAmount(check.requested.FeeLamports)
	if !check.retry && ((check.countLimited && check.availableTrades == 0) || input > check.availableInput || fee > check.availableFee) {
		return false, ErrAutomationBudgetExhausted
	}
	return check.retry, nil
}

var ErrAutomationBudget = errors.New("Jupiter lifetime automation budget refused")

// Exhaustion is a definitive refusal before wallet signing. Storage, request
// and transport errors must remain distinguishable from this outcome.
var ErrAutomationBudgetExhausted = fmt.Errorf("%w: limits exhausted", ErrAutomationBudget)

// AutomationBudgetExhaustedExitCode is the signer process's definitive budget refusal.
const AutomationBudgetExhaustedExitCode = 17

type BudgetCharge struct {
	PolicySHA256    string `json:"policy_sha256"`
	IntentID        string `json:"intent_id"`
	ReservationID   string `json:"reservation_id"`
	CandidateSHA256 string `json:"candidate_sha256"`
	InputMint       string `json:"input_mint"`
	InputAmount     string `json:"input_amount"`
	FeeLamports     string `json:"fee_lamports"`
}

func (charge BudgetCharge) valid() bool {
	_, amountOK := quotes.PositiveAmount(charge.InputAmount)
	_, feeOK := quotes.PositiveAmount(charge.FeeLamports)
	return amountOK && feeOK && reservationHash(charge.PolicySHA256) && reservationHash(charge.CandidateSHA256) &&
		jupiter_execution.ValidID(charge.IntentID) && jupiter_execution.ValidID(charge.ReservationID) &&
		solana_balance.ValidAddress(charge.InputMint)
}

// BudgetStore belongs to the signing identity. Charge must atomically durably
// debit budget before signing and accept exact retries at no additional cost.
type BudgetStore interface {
	Charge(context.Context, AutomationBudget, BudgetCharge) error
}
