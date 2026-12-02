package jupiter_signing

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/local_signer_keys"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	automationJournalName   = "automation_budget.jsonl"
	automationBudgetMarker  = "automation_budget.initialized"
	automationJournalHeader = "{\"schema_version\":\"1\"}\n"
	maxAutomationJournal    = 16 << 20
)

// LocalBudget is the Windows signer-owned journal. It does not accept a path
// or ledger write from the executor or reservation store.
type LocalBudget struct{ path string }

func InitLocalBudget(vault string) error {
	// Creating the marker first prevents a missing journal from being treated
	// as a previously uninitialized vault. A partial provisioning fails closed.
	if err := local_signer_keys.CreatePrivateJournal(filepath.Join(vault, automationBudgetMarker), []byte(automationJournalHeader)); err != nil {
		return err
	}
	return local_signer_keys.CreatePrivateJournal(filepath.Join(vault, automationJournalName), []byte(automationJournalHeader))
}

func OpenLocalBudget(ctx context.Context, vault string) (*LocalBudget, error) {
	budget := &LocalBudget{path: filepath.Join(vault, automationJournalName)}
	if err := local_signer_keys.WithPrivateJournal(ctx, filepath.Join(vault, automationBudgetMarker), int64(len(automationJournalHeader)),
		func(file *os.File) error {
			header, err := io.ReadAll(io.LimitReader(file, int64(len(automationJournalHeader))+1))
			if err != nil || string(header) != automationJournalHeader {
				return ErrAutomationBudget
			}
			return nil
		}); err != nil {
		return nil, ErrAutomationBudget
	}
	err := local_signer_keys.WithPrivateJournal(ctx, budget.path, maxAutomationJournal, func(file *os.File) error {
		_, err := readBudgetCharges(ctx, file)
		return err
	})
	if err != nil {
		return nil, ErrAutomationBudget
	}
	return budget, nil
}

func (budget *LocalBudget) Charge(ctx context.Context, limits AutomationBudget, charge BudgetCharge) error {
	if !limits.valid() || !charge.valid() {
		return ErrAutomationBudget
	}
	err := local_signer_keys.WithPrivateJournal(ctx, budget.path, maxAutomationJournal, func(file *os.File) error {
		charges, err := readBudgetCharges(ctx, file)
		if err != nil {
			return err
		}
		retry, err := checkBudgetCharge(limits, charges, charge)
		if err != nil {
			return err
		}
		if err = ctx.Err(); err != nil {
			return err
		}
		if !retry {
			wire, err := json.Marshal(charge)
			if err != nil {
				return err
			}
			position, err := file.Seek(0, io.SeekCurrent)
			if err != nil || position+int64(len(wire))+1 > maxAutomationJournal {
				return ErrAutomationBudget
			}
			if _, err = file.Write(append(wire, '\n')); err != nil {
				return err
			}
		}
		// A successful retry must also cover a previous unsuccessful Sync.
		return file.Sync()
	})
	if err == ErrAutomationBudgetExhausted {
		return err
	}
	if err != nil {
		return ErrAutomationBudget
	}
	return nil
}

func (charge BudgetCharge) valid() bool {
	_, amountOK := quotes.PositiveAmount(charge.InputAmount)
	_, feeOK := quotes.PositiveAmount(charge.FeeLamports)
	return amountOK && feeOK && reservationHash(charge.PolicySHA256) && reservationHash(charge.CandidateSHA256) &&
		jupiter_execution.ValidID(charge.IntentID) && jupiter_execution.ValidID(charge.ReservationID) &&
		solana_balance.ValidAddress(charge.InputMint)
}

func readBudgetCharges(ctx context.Context, file *os.File) ([]BudgetCharge, error) {
	reader := bufio.NewReader(file)
	header, err := reader.ReadSlice('\n')
	if err != nil || string(header) != automationJournalHeader {
		return nil, ErrAutomationBudget
	}
	var charges []BudgetCharge
	seenIntents, seenReservations := make(map[string]bool), make(map[string]bool)
	for ctx.Err() == nil {
		row, err := reader.ReadSlice('\n')
		if err == io.EOF && len(row) == 0 {
			return charges, nil
		}
		var charge BudgetCharge
		if err != nil || json.Unmarshal(row, &charge) != nil || !charge.valid() ||
			seenIntents[charge.IntentID] || seenReservations[charge.ReservationID] {
			return nil, ErrAutomationBudget
		}
		canonical, err := json.Marshal(charge)
		if err != nil || !bytes.Equal(row[:len(row)-1], canonical) {
			return nil, ErrAutomationBudget
		}
		seenIntents[charge.IntentID], seenReservations[charge.ReservationID] = true, true
		charges = append(charges, charge)
	}
	return nil, ctx.Err()
}

func checkBudgetCharge(limits AutomationBudget, charges []BudgetCharge, requested BudgetCharge) (retry bool, err error) {
	availableInput, _ := quotes.PositiveAmount(limits.MaximumInputAmountByMint[requested.InputMint])
	availableFee, _ := quotes.PositiveAmount(limits.MaximumTotalFeeLamports)
	availableTrades := limits.MaximumTrades
	for _, charge := range charges {
		if charge.IntentID == requested.IntentID || charge.ReservationID == requested.ReservationID {
			if charge != requested {
				return false, ErrAutomationBudget
			}
			retry = true
		}
		if charge.PolicySHA256 != requested.PolicySHA256 {
			continue
		}
		fee, _ := quotes.PositiveAmount(charge.FeeLamports)
		if fee > availableFee || availableTrades == 0 {
			return false, ErrAutomationBudget
		}
		availableFee -= fee
		availableTrades--
		if charge.InputMint == requested.InputMint {
			input, _ := quotes.PositiveAmount(charge.InputAmount)
			if input > availableInput {
				return false, ErrAutomationBudget
			}
			availableInput -= input
		}
	}
	input, _ := quotes.PositiveAmount(requested.InputAmount)
	fee, _ := quotes.PositiveAmount(requested.FeeLamports)
	if !retry && (availableTrades == 0 || input > availableInput || fee > availableFee) {
		return false, ErrAutomationBudgetExhausted
	}
	return retry, nil
}
