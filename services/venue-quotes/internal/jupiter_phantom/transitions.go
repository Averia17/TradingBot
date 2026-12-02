package jupiter_phantom

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"

	"github.com/jackc/pgx/v5"
	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const canaryUSDC = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"

// RecordPrepared stores the exact typed candidate before the caller can reserve
// funds or expose the transaction to a wallet. An equal retry reuses it.
func (store *Postgres) RecordPrepared(ctx context.Context, runID string, expected Stage, prepared jupiter.PreparedSwap) (Run, error) {
	var next Stage
	switch expected {
	case StageStarted, StageBuyPrepared:
		next = StageBuyPrepared
	case StageBuySettled, StageSellPrepared:
		next = StageSellPrepared
	default:
		return Run{}, ErrConflict
	}
	side, input, output := "BUY", canaryUSDC, solana_balance.XStockNVDAMint
	if next == StageSellPrepared {
		side, input, output = "SELL", output, input
	}
	if prepared.Owner != store.owner || !validCanaryPreparedTransport(prepared) || prepared.State != "prepared" ||
		prepared.Network != quotes.SolanaMainnet || prepared.Side != side || prepared.InputMint != input || prepared.OutputMint != output ||
		prepared.AssetMint != solana_balance.XStockNVDAMint || prepared.Router != "metis" || prepared.TransactionVersion != 0 {
		return Run{}, ErrInvalid
	}
	for _, amount := range []string{prepared.InAmount, prepared.MinOutAmount, prepared.LastValidBlockHeight} {
		if _, ok := quotes.PositiveAmount(amount); !ok {
			return Run{}, ErrInvalid
		}
	}
	if _, ok := canaryBase64(prepared.TransactionBase64, 1232); !ok {
		return Run{}, ErrInvalid
	}
	return store.change(ctx, runID, expected, next, func(run Run) bool { return sameJSON(run.Prepared, &prepared) }, func(run *Run) error {
		if side == "SELL" && (run.Buy == nil || prepared.InAmount != run.Buy.OutputAmount) {
			return ErrConflict
		}
		run.Prepared = &prepared
		return nil
	})
}

func validCanaryPreparedTransport(prepared jupiter.PreparedSwap) bool {
	switch prepared.ExecutionTransport {
	case "":
		return prepared.SchemaVersion == "1" && jupiter_execution.ValidProviderRequestID(prepared.ProviderRequestID)
	case jupiter.SolanaRPCTransport:
		return prepared.SchemaVersion == "2" && prepared.ProviderRequestID == ""
	default:
		return false
	}
}

// RecordSigned binds the signer-approved payload to the stored candidate and
// IDs. The executor independently authenticates the approval's signature.
func (store *Postgres) RecordSigned(ctx context.Context, runID string, expected Stage, request jupiter_execution.Request) (Run, error) {
	next, valid := advanceLeg(expected, StageBuyPrepared, StageSellPrepared, StageBuySigned, StageSellSigned)
	if !valid {
		return Run{}, ErrConflict
	}
	return store.change(ctx, runID, expected, next, func(run Run) bool { return run.Signed != nil && *run.Signed == request }, func(run *Run) error {
		if _, _, ok := boundCanaryApproval(*run, request); !ok {
			return ErrInvalid
		}
		run.Signed = &request
		return nil
	})
}

// ClaimSubmission grants exactly one caller the right to attempt submission.
// After a lost response the submitting stage allows reconciliation only.
func (store *Postgres) ClaimSubmission(ctx context.Context, runID string, expected Stage) (Run, error) {
	next, valid := advanceLeg(expected, StageBuySigned, StageSellSigned, StageBuySubmitting, StageSellSubmitting)
	if !valid {
		return Run{}, ErrConflict
	}
	return store.change(ctx, runID, expected, next, nil, func(run *Run) error {
		if run.Prepared == nil || run.Signed == nil {
			return ErrUnavailable
		}
		return nil
	})
}

// RecordSettlement advances a submitting leg after the account writer has
// finalized and reconciled its exact transaction. BUY's actual output becomes
// SELL's only permitted input amount.
func (store *Postgres) RecordSettlement(ctx context.Context, runID string, expected Stage, proof solana_balance.Settlement) (Run, error) {
	next, valid := advanceLeg(expected, StageBuySubmitting, StageSellSubmitting, StageBuySettled, StageComplete)
	if !valid {
		return Run{}, ErrConflict
	}
	prior := func(run Run) bool {
		if next == StageBuySettled {
			return sameJSON(run.Buy, &proof)
		}
		return sameJSON(run.Sell, &proof)
	}
	return store.change(ctx, runID, expected, next, prior, func(run *Run) error {
		if run.Signed == nil || !settlementMatchesCanary(*run, proof) {
			return ErrInvalid
		}
		if next == StageBuySettled {
			run.Buy = &proof
		} else {
			run.Sell = &proof
		}
		run.Prepared, run.Signed = nil, nil
		return nil
	})
}

// RecordFailure records the finalized fee-only proof already reconciled by the
// account writer. The failed owner remains blocked from starting another run.
func (store *Postgres) RecordFailure(ctx context.Context, runID string, expected Stage, proof solana_balance.FailedSettlement) (Run, error) {
	if expected != StageBuySubmitting && expected != StageSellSubmitting {
		return Run{}, ErrConflict
	}
	prior := func(run Run) bool {
		return run.Failure != nil && (run.Buy == nil) == (expected == StageBuySubmitting) && run.Failure.SameExecution(proof) &&
			proof.Matches(run.Failure.Signature, run.Failure.SignedTransactionSHA256, run.Failure.FeeLamports, run.Failure.TransactionSlot)
	}
	return store.change(ctx, runID, expected, StageFailed, prior, func(run *Run) error {
		if run.Signed == nil {
			return ErrInvalid
		}
		signed, approval, valid := boundCanaryApproval(*run, *run.Signed)
		if !valid || !proof.Matches(signed.Signature, signed.SHA256, approval.Settlement.MaximumFeeLamports, 1) {
			return ErrInvalid
		}
		run.Failure = &proof
		run.Prepared, run.Signed = nil, nil
		return nil
	})
}

func (store *Postgres) change(ctx context.Context, runID string, expected, next Stage, replay func(Run) bool, apply func(*Run) error) (Run, error) {
	if !jupiter_execution.ValidID(runID) {
		return Run{}, ErrInvalid
	}
	return store.transact(ctx, func(tx pgx.Tx) (Run, error) {
		run, err := scanRun(tx.QueryRow(ctx, selectRun+" WHERE r.run_id=$1 AND r.owner=$2 FOR UPDATE OF r", runID, store.owner))
		if err != nil {
			return Run{}, err
		}
		if run.Stage == next && replay != nil && replay(run) {
			return run, nil
		}
		if run.Stage != expected || expected == next {
			return Run{}, ErrConflict
		}
		if err := apply(&run); err != nil {
			return Run{}, err
		}
		payload, err := json.Marshal(runPayload{Prepared: run.Prepared, Signed: run.Signed, Buy: run.Buy, Sell: run.Sell, Failure: run.Failure})
		if err != nil {
			return Run{}, ErrInvalid
		}
		updated, err := tx.Exec(ctx, `UPDATE jupiter_phantom_canary_runs SET stage=$1, payload=$2
			WHERE run_id=$3 AND owner=$4 AND stage=$5`, next, payload, runID, store.owner, expected)
		if err != nil {
			return Run{}, databaseError(err)
		}
		if updated.RowsAffected() != 1 {
			return Run{}, ErrConflict
		}
		run.Stage = next
		return run, nil
	})
}

func advanceLeg(expect, buyFrom, sellFrom, buyTo, sellTo Stage) (Stage, bool) {
	switch expect {
	case buyFrom:
		return buyTo, true
	case sellFrom:
		return sellTo, true
	default:
		return "", false
	}
}

func sameJSON(left, right any) bool {
	a, errA := json.Marshal(left)
	b, errB := json.Marshal(right)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

func canaryBase64(value string, maximumBytes int) ([]byte, bool) {
	if value == "" || len(value) > base64.StdEncoding.EncodedLen(maximumBytes) {
		return nil, false
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(value)
	return decoded, err == nil && len(decoded) > 0 && len(decoded) <= maximumBytes && base64.StdEncoding.EncodeToString(decoded) == value
}

func boundCanaryApproval(run Run, request jupiter_execution.Request) (jupiter.SignedTransaction, jupiter_execution.Approval, bool) {
	var approval jupiter_execution.Approval
	var zero jupiter.SignedTransaction
	if run.Prepared == nil {
		return zero, approval, false
	}
	payload, payloadOK := canaryBase64(request.Approval, 2048)
	approvalSignature, signatureOK := canaryBase64(request.ApprovalSignature, ed25519.SignatureSize)
	if !payloadOK || !signatureOK || len(approvalSignature) != ed25519.SignatureSize || json.Unmarshal(payload, &approval) != nil {
		return zero, approval, false
	}
	canonical, err := json.Marshal(approval)
	prepared := run.Prepared
	if !validCanaryPreparedTransport(*prepared) {
		return zero, approval, false
	}
	intent, reservation := run.IDs.BuyIntentID, run.IDs.BuyReservationID
	if prepared.Side == "SELL" {
		intent, reservation = run.IDs.SellIntentID, run.IDs.SellReservationID
	}
	signed, signErr := jupiter.ValidateSignedSwap(request.SignedTransaction, run.IDs.Owner)
	terms := approval.Settlement
	approvalVersion := "2"
	if prepared.ExecutionTransport == jupiter.SolanaRPCTransport {
		approvalVersion = "3"
	}
	if err != nil || signErr != nil || !bytes.Equal(payload, canonical) || approval.SchemaVersion != approvalVersion ||
		approval.Network != quotes.SolanaMainnet || approval.Owner != run.IDs.Owner || approval.IntentID != intent ||
		approval.ReservationID != reservation || approval.ExecutionTransport != prepared.ExecutionTransport ||
		approval.ProviderRequestID != prepared.ProviderRequestID ||
		approval.LastValidBlockHeight != prepared.LastValidBlockHeight || approval.ExpiresAt.IsZero() ||
		approval.SignedTransactionSHA256 != signed.SHA256 || terms == nil || !terms.Valid() || terms.SignedTransactionSHA256 != signed.SHA256 ||
		terms.InputMint != prepared.InputMint || terms.OutputMint != prepared.OutputMint || terms.InputAmount != prepared.InAmount ||
		(prepared.ExecutionTransport == jupiter.SolanaRPCTransport && terms.LoadedAddresses == nil) ||
		!sameCanaryMessage(prepared.TransactionBase64, request.SignedTransaction) {
		return zero, approval, false
	}
	return signed, approval, true
}

func sameCanaryMessage(candidate, signed string) bool {
	signedTx, err := solana.TransactionFromBase64(signed)
	if err != nil || len(signedTx.Signatures) != 1 {
		return false
	}
	signedTx.Signatures[0] = solana.Signature{}
	unsigned, err := signedTx.ToBase64()
	return err == nil && candidate == unsigned
}

func settlementMatchesCanary(run Run, proof solana_balance.Settlement) bool {
	signed, approval, valid := boundCanaryApproval(run, *run.Signed)
	if !valid || proof.Signature != signed.Signature || proof.SignedTransactionSHA256 != signed.SHA256 ||
		proof.InputAmount != approval.Settlement.InputAmount || proof.TransactionSlot == 0 || proof.ContextSlot < proof.TransactionSlot || proof.ObservedAt.IsZero() {
		return false
	}
	output, outputOK := quotes.PositiveAmount(proof.OutputAmount)
	fee, feeOK := quotes.PositiveAmount(proof.FeeLamports)
	minimum, _ := quotes.PositiveAmount(approval.Settlement.MinimumOutputAmount)
	maximumFee, _ := quotes.PositiveAmount(approval.Settlement.MaximumFeeLamports)
	return outputOK && feeOK && output >= minimum && fee <= maximumFee
}
