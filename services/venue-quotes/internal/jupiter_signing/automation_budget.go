package jupiter_signing

import (
	"context"
	"errors"
	"fmt"

	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

// AutomationBudget caps transactions and their maximum economic exposure over
// the lifetime of one exact signed owner policy.
type AutomationBudget struct {
	MaximumTrades            uint32            `json:"maximum_trades"`
	MaximumInputAmountByMint map[string]string `json:"maximum_input_amount_by_mint"`
	MaximumTotalFeeLamports  string            `json:"maximum_total_fee_lamports"`
}

func (budget AutomationBudget) valid() bool {
	if budget.MaximumTrades == 0 || budget.MaximumTrades > 10_000 ||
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

var ErrAutomationBudget = errors.New("Jupiter lifetime automation budget refused")

// Exhaustion is a definitive refusal before wallet signing. Storage, request
// and transport errors must remain distinguishable from this outcome.
var ErrAutomationBudgetExhausted = fmt.Errorf("%w: limits exhausted", ErrAutomationBudget)

type BudgetCharge struct {
	PolicySHA256    string `json:"policy_sha256"`
	IntentID        string `json:"intent_id"`
	ReservationID   string `json:"reservation_id"`
	CandidateSHA256 string `json:"candidate_sha256"`
	InputMint       string `json:"input_mint"`
	InputAmount     string `json:"input_amount"`
	FeeLamports     string `json:"fee_lamports"`
}

// BudgetStore belongs to the signing identity. Charge must atomically durably
// debit budget before signing and accept exact retries at no additional cost.
type BudgetStore interface {
	Charge(context.Context, AutomationBudget, BudgetCharge) error
}
