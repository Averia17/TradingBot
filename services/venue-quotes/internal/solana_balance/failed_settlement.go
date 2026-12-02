package solana_balance

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"strconv"
	"strings"
	"time"
)

// FailedSettlement is finalized evidence of the fee charged for one signed
// transaction whose native and token balances changed only by the payer fee.
type FailedSettlement struct {
	GenesisHash             string    `json:"genesis_hash"`
	Signature               string    `json:"signature"`
	SignedTransactionSHA256 string    `json:"signed_transaction_sha256"`
	TransactionSlot         uint64    `json:"transaction_slot"`
	ContextSlot             uint64    `json:"context_slot"`
	FeeLamports             string    `json:"fee_lamports"`
	ObservedAt              time.Time `json:"observed_at"`
}

// Matches validates the evidence against the transaction and reservation.
// Callers compare GenesisHash against the genesis pinned for their deployment.
func (proof FailedSettlement) Matches(signature, signedHash, maximumFee string, minimumSlot uint64) bool {
	fee, feeOK := parseSettlementAmount(proof.FeeLamports)
	maximum, maxOK := parseSettlementAmount(maximumFee)
	return proof.Signature == signature && validBase58(signature, 64, 88) && signature != strings.Repeat("1", 64) &&
		proof.SignedTransactionSHA256 == signedHash && validSettlementHash(signedHash) &&
		validSettlementAddress(proof.GenesisHash) && minimumSlot > 0 && proof.TransactionSlot >= minimumSlot &&
		proof.ContextSlot >= proof.TransactionSlot && !proof.ObservedAt.IsZero() && !proof.ObservedAt.After(time.Now()) &&
		feeOK && maxOK && fee > 0 && fee <= maximum
}

// SameExecution compares the stable observations of one failed transaction.
func (proof FailedSettlement) SameExecution(other FailedSettlement) bool {
	return proof.GenesisHash == other.GenesisHash && proof.Signature == other.Signature &&
		proof.SignedTransactionSHA256 == other.SignedTransactionSHA256 && proof.TransactionSlot == other.TransactionSlot &&
		proof.FeeLamports == other.FeeLamports
}

// ObserveFailedSettlement requires finalized instruction failure and complete
// rollback evidence at or above minimumSlot. An absent status remains pending.
func (client *Client) ObserveFailedSettlement(ctx context.Context, signature string, expected SettlementExpectation, minimumSlot uint64) (FailedSettlement, error) {
	observed, err := client.observeFinalizedSettlement(ctx, signature, expected, minimumSlot)
	if err != nil {
		return FailedSettlement{}, err
	}
	if observed.failure == nil {
		return FailedSettlement{}, ErrSettlementMismatch
	}
	if !supportedFailedInstruction(observed.failure, observed.instructionCount) ||
		!supportedFailedInstruction(observed.meta.Error, observed.instructionCount) {
		return FailedSettlement{}, ErrUnavailable
	}
	if err := observed.verifyRollback(client.owner, expected); err != nil {
		return FailedSettlement{}, err
	}
	proof := FailedSettlement{
		GenesisHash: client.genesis, Signature: signature, SignedTransactionSHA256: expected.SignedTransactionSHA256,
		TransactionSlot: observed.slot, ContextSlot: observed.contextSlot,
		FeeLamports: strconv.FormatUint(*observed.meta.Fee, 10), ObservedAt: time.Now().UTC(),
	}
	if !proof.Matches(signature, expected.SignedTransactionSHA256, expected.MaximumFeeLamports, minimumSlot) {
		return FailedSettlement{}, ErrSettlementMismatch
	}
	return proof, nil
}

func (observed finalizedSettlement) verifyRollback(owner string, expected SettlementExpectation) error {
	meta := observed.meta
	if len(meta.PreBalances) != observed.accountCount || len(meta.PostBalances) != observed.accountCount {
		return ErrUnavailable
	}
	for i := range observed.accountCount {
		if meta.PreBalances[i] == nil || meta.PostBalances[i] == nil {
			return ErrUnavailable
		}
		if i != 0 && *meta.PreBalances[i] != *meta.PostBalances[i] {
			return ErrSettlementMismatch
		}
	}
	fee := *meta.Fee
	payerPre, payerPost := *meta.PreBalances[0], *meta.PostBalances[0]
	if fee == 0 || payerPre < payerPost || payerPre-payerPost != fee {
		return ErrSettlementMismatch
	}
	pre, gotPre := readSettlementTokens(meta.PreTokenBalances, observed.accountCount)
	post, gotPost := readSettlementTokens(meta.PostTokenBalances, observed.accountCount)
	input, gotInput := pre[observed.inputIndex]
	output, gotOutput := pre[observed.outputIndex]
	_, gotPostInput := post[observed.inputIndex]
	_, gotPostOutput := post[observed.outputIndex]
	if !gotPre || !gotPost || !gotInput || !gotOutput || !gotPostInput || !gotPostOutput {
		return ErrUnavailable
	}
	if !input.matches(owner, expected.InputMint, expected.tokenProgram(expected.InputMint), expected.InputDecimals) ||
		!output.matches(owner, expected.OutputMint, expected.tokenProgram(expected.OutputMint), expected.OutputDecimals) ||
		*meta.PreBalances[observed.inputIndex] == 0 || *meta.PreBalances[observed.outputIndex] == 0 || !maps.Equal(pre, post) {
		return ErrSettlementMismatch
	}
	return nil
}

func supportedFailedInstruction(raw json.RawMessage, instructionCount int) bool {
	var failure []json.RawMessage
	if !decodeSingleFailureField(raw, "InstructionError", &failure) || len(failure) != 2 {
		return false
	}
	var index *uint8
	if json.Unmarshal(failure[0], &index) != nil || index == nil || int(*index) >= instructionCount {
		return false
	}
	var custom *uint32
	if decodeSingleFailureField(failure[1], "Custom", &custom) {
		return custom != nil
	}
	var reason string
	if json.Unmarshal(failure[1], &reason) != nil {
		return false
	}
	// These are recognized fee-bearing instruction failure variants. Other
	// transaction or instruction errors remain inconclusive for this observer.
	switch reason {
	case "GenericError", "InvalidArgument", "InvalidInstructionData", "InvalidAccountData", "InsufficientFunds",
		"IncorrectProgramId", "UninitializedAccount", "NotEnoughAccountKeys", "ArithmeticOverflow",
		"ComputationalBudgetExceeded", "ProgramFailedToComplete":
		return true
	default:
		return false
	}
}

func decodeSingleFailureField(raw json.RawMessage, field string, dst any) bool {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return false
	}
	name, err := decoder.Token()
	if err != nil || name != field || decoder.Decode(dst) != nil {
		return false
	}
	end, err := decoder.Token()
	return err == nil && end == json.Delim('}')
}
