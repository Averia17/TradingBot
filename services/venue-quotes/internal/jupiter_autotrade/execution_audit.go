package jupiter_autotrade

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const auditQuoteMaxAge = 2 * time.Minute

type executionAuditReader interface {
	AuditEvidence(context.Context, string, string) (jupiter_execution.AuditEvidence, error)
}

type ExecutionAuditRow struct {
	Version          string              `json:"schema_version"`
	Slot             time.Time           `json:"slot_utc"`
	DecisionID       string              `json:"decision_id"`
	IntentID         string              `json:"intent_id"`
	Side             string              `json:"side"`
	Outcome          string              `json:"outcome"`
	ProofStatus      string              `json:"proof_status"`
	QuoteStatus      string              `json:"quote_status"`
	ClaimedAt        *time.Time          `json:"submission_claimed_at,omitempty"`
	ObservedAt       *time.Time          `json:"finalized_observation_at,omitempty"`
	InputMint        string              `json:"input_mint,omitempty"`
	OutputMint       string              `json:"output_mint,omitempty"`
	InputAmount      string              `json:"actual_input_raw,omitempty"`
	OutputAmount     string              `json:"actual_output_raw,omitempty"`
	SignedMinOut     string              `json:"signed_min_output_raw,omitempty"`
	FeeLamports      string              `json:"actual_fee_lamports,omitempty"`
	Quote            *quotes.Observation `json:"indicative_quote,omitempty"`
	OutputVsQuoteBPS string              `json:"actual_output_vs_indicative_bps,omitempty"`
}

type executionAuditCandidate struct {
	row                                       ExecutionAuditRow
	raw, reservationID, walletHash, assetMint string
	signature                                 *string
	before, after                             json.RawMessage
}

// ExecutionAudit joins two read-only journals by their immutable trade IDs.
// The execution reader consults stored proofs and does not issue RPC calls.
func (store *Postgres) ExecutionAudit(ctx context.Context, owner string, before *time.Time, execution executionAuditReader) ([]ExecutionAuditRow, error) {
	if !validStoreOwner(owner) || execution == nil {
		return nil, ErrStoreInvalid
	}
	rows, err := store.pool.Query(ctx, `SELECT a.slot_utc, a.decision_id, a.intent_id::text, a.reservation_id::text,
		a.side, a.raw_amount, a.wallet_sha256, a.asset_mint, a.signature, COALESCE(a.outcome, 'pending'),
		w.before_observation, w.after_observation
		FROM jupiter_autotrade_attempts a LEFT JOIN jupiter_research_shadow_windows w
		ON w.owner = a.owner AND w.slot_utc = a.slot_utc
		WHERE a.owner = $1 AND ($2::timestamptz IS NULL OR a.slot_utc < $2)
		ORDER BY a.slot_utc DESC LIMIT 100`, owner, before)
	if err != nil {
		return nil, storeDatabaseError(err)
	}
	defer rows.Close()
	candidates := make([]executionAuditCandidate, 0)
	for rows.Next() {
		var candidate executionAuditCandidate
		row := &candidate.row
		if err := rows.Scan(&row.Slot, &row.DecisionID, &row.IntentID, &candidate.reservationID, &row.Side,
			&candidate.raw, &candidate.walletHash, &candidate.assetMint, &candidate.signature, &row.Outcome, &candidate.before, &candidate.after); err != nil {
			return nil, storeDatabaseError(err)
		}
		row.Slot = row.Slot.UTC()
		candidates = append(candidates, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, storeDatabaseError(err)
	}
	rows.Close()

	report := make([]ExecutionAuditRow, 0, len(candidates))
	for _, candidate := range candidates {
		row := candidate.row
		row.Version, row.ProofStatus, row.QuoteStatus = "1.0", "not_submitted", "not_applicable"
		if candidate.signature != nil {
			evidence, err := execution.AuditEvidence(ctx, owner, row.IntentID)
			if err != nil && !errors.Is(err, jupiter_execution.ErrNotFound) {
				return nil, err
			}
			row.ProofStatus = "unavailable"
			if err == nil {
				attachExecutionAudit(&row, candidate, evidence)
			}
		}
		report = append(report, row)
	}
	return report, nil
}

func attachExecutionAudit(row *ExecutionAuditRow, candidate executionAuditCandidate, evidence jupiter_execution.AuditEvidence) {
	trade := Trade{ReservationID: candidate.reservationID, Side: row.Side, RawAmount: candidate.raw, AssetMint: candidate.assetMint}
	if !matchesExecutionEvidence(trade, *candidate.signature, evidence) {
		row.ProofStatus = "identity_mismatch"
		return
	}
	expect := evidence.Expectation
	row.InputMint, row.OutputMint, row.SignedMinOut = expect.InputMint, expect.OutputMint, expect.MinimumOutputAmount
	row.ClaimedAt = &evidence.ClaimedAt
	switch {
	case evidence.Settlement != nil && row.Outcome == OutcomeSettled:
		fill := evidence.Settlement
		row.ProofStatus = "finalized_fill"
		row.InputAmount, row.OutputAmount, row.FeeLamports, row.ObservedAt =
			fill.InputAmount, fill.OutputAmount, fill.FeeLamports, &fill.ObservedAt
		row.Quote, row.QuoteStatus = auditIndicativeQuote(candidate, *expect, evidence.ClaimedAt)
		if row.Quote != nil {
			row.OutputVsQuoteBPS = shadowReturnBPS(row.Quote.OutAmount, row.OutputAmount).FloatString(4)
		}
	case evidence.Failure != nil && row.Outcome == OutcomeFailed:
		proof := evidence.Failure
		row.ProofStatus, row.FeeLamports, row.ObservedAt = "finalized_failure_fee", proof.FeeLamports, &proof.ObservedAt
	case evidence.Settlement != nil || evidence.Failure != nil:
		row.ProofStatus = "outcome_unconfirmed"
	}
}

func matchesExecutionEvidence(trade Trade, signature string, evidence jupiter_execution.AuditEvidence) bool {
	proof := evidence.Expectation
	if signature != evidence.Signature || trade.ReservationID != evidence.ReservationID ||
		proof == nil || trade.RawAmount != proof.InputAmount {
		return false
	}
	switch trade.Side {
	case "BUY":
		return proof.InputMint == USDCMint && proof.InputDecimals == 6 && proof.OutputDecimals == 8 &&
			solana_balance.IsXStockMint(proof.OutputMint) && (trade.AssetMint == "" || trade.AssetMint == proof.OutputMint)
	case "SELL":
		return proof.OutputMint == USDCMint && proof.OutputDecimals == 6 && proof.InputDecimals == 8 &&
			solana_balance.IsXStockMint(proof.InputMint) && (trade.AssetMint == "" || trade.AssetMint == proof.InputMint)
	default:
		return false
	}
}

func auditIndicativeQuote(candidate executionAuditCandidate, proof solana_balance.SettlementExpectation, claimed time.Time) (*quotes.Observation, string) {
	var before shadowBefore
	var after shadowAfter
	if json.Unmarshal(candidate.before, &before) != nil || json.Unmarshal(candidate.after, &after) != nil ||
		after.Status != "completed" || after.CompletedAt == nil || after.DecisionID != candidate.row.DecisionID {
		return nil, "unmatched_signal"
	}
	if candidate.assetMint != "" {
		if after.ExecutionWalletSHA != candidate.walletHash {
			return nil, "unmatched_signal"
		}
		if after.ExecutionQuote == nil {
			return nil, "quote_unavailable"
		}
		return checkAuditQuote(*after.ExecutionQuote, proof, *after.CompletedAt, claimed)
	}
	if before.SnapshotSHA256 != candidate.walletHash {
		return nil, "unmatched_signal"
	}
	status := "quote_unavailable"
	for _, pair := range after.Quotes {
		side := pair.Buy
		if candidate.row.Side == "SELL" {
			side = pair.Sell
		}
		if !matchesAuditPair(side, proof) {
			continue
		}
		if side.Quote.InAmount != proof.InputAmount {
			status = "size_mismatch"
			continue
		}
		return checkAuditQuote(side, proof, *after.CompletedAt, claimed)
	}
	return nil, status
}

func checkAuditQuote(side shadowQuote, proof solana_balance.SettlementExpectation, completed, claimed time.Time) (*quotes.Observation, string) {
	if !matchesAuditPair(side, proof) {
		return nil, "quote_unavailable"
	}
	quote := side.Quote
	if quote.InAmount != proof.InputAmount {
		return nil, "size_mismatch"
	}
	if _, ok := quotes.PositiveAmount(quote.OutAmount); !ok || quote.Firmness != "indicative" ||
		quote.Provider != "jupiter" || quote.ObservedAt.Before(completed) {
		return nil, "quote_unavailable"
	}
	if quote.ObservedAt.After(claimed) {
		return nil, "quote_after_submission_claim"
	}
	if claimed.Sub(quote.ObservedAt) > auditQuoteMaxAge ||
		quote.ProviderExpiresAt != nil && !claimed.Before(*quote.ProviderExpiresAt) {
		return nil, "quote_stale_at_submission_claim"
	}
	return quote, "matched_indicative"
}

func matchesAuditPair(side shadowQuote, proof solana_balance.SettlementExpectation) bool {
	quote := side.Quote
	return side.Status == "available" && quote != nil && quote.Network == quotes.SolanaMainnet &&
		quote.InputMint == proof.InputMint && quote.OutputMint == proof.OutputMint
}
