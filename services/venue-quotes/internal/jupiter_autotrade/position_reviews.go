package jupiter_autotrade

import (
	"context"
	"errors"
	"math"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/quotes"
)

type positionReviews struct {
	accounts  *Postgres
	execution *jupiter_execution.Postgres
}

func (reviews *positionReviews) saveHold(ctx context.Context, wallet Wallet, slot time.Time, signal Signal, now time.Time) error {
	if signal.ReviewAfterHours < 1 || signal.ReviewAfterHours > 8760 {
		return ErrRecommendation
	}
	reviewAt := now.Add(time.Duration(signal.ReviewAfterHours) * time.Hour)
	_, err := reviews.accounts.pool.Exec(ctx, `INSERT INTO jupiter_position_review_deferrals
		(owner, wallet_sha256, slot_utc, decision_id, review_at) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (owner) DO UPDATE SET wallet_sha256 = excluded.wallet_sha256, slot_utc = excluded.slot_utc,
			decision_id = excluded.decision_id, review_at = excluded.review_at
		WHERE jupiter_position_review_deferrals.slot_utc < excluded.slot_utc`,
		wallet.Owner, wallet.SnapshotSHA256, slot, signal.ID, reviewAt)
	return storeDatabaseError(err)
}

func (reviews *positionReviews) due(ctx context.Context, wallet Wallet, now time.Time) (bool, error) {
	var holdSlot, holdReviewAt time.Time
	err := reviews.accounts.pool.QueryRow(ctx, `SELECT slot_utc, review_at FROM jupiter_position_review_deferrals
		WHERE owner = $1 AND wallet_sha256 = $2`, wallet.Owner, wallet.SnapshotSHA256).Scan(&holdSlot, &holdReviewAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, storeDatabaseError(err)
	}
	latest, err := scanStoreAttempt(reviews.accounts.pool.QueryRow(ctx, "SELECT "+storeAttemptColumns+
		" FROM jupiter_autotrade_attempts WHERE owner = $1 AND outcome = 'settled' ORDER BY slot_utc DESC LIMIT 1", wallet.Owner))
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, err
	}
	if holdSlot.After(latest.Slot) {
		return !now.Before(holdReviewAt), nil
	}
	if latest.AssetMint != wallet.AssetMint || latest.ReviewAfterHours == 0 {
		return true, nil
	}
	evidence, err := reviews.execution.AuditEvidence(ctx, wallet.Owner, latest.IntentID)
	if errors.Is(err, jupiter_execution.ErrNotFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	proof, expect := evidence.Settlement, evidence.Expectation
	if proof == nil || expect == nil || evidence.Signature != latest.Signature ||
		evidence.ReservationID != latest.ReservationID || expect.InputAmount != latest.RawAmount ||
		!auditRouteMatches(latest.Side, *expect) {
		return true, nil
	}
	before, _ := strconv.ParseUint(latest.PositionBeforeRaw, 10, 64)
	if !matchesReviewedPosition(wallet, latest.Side, before, proof.InputAmount, proof.OutputAmount, expect.InputMint, expect.OutputMint) {
		return true, nil
	}
	return !now.Before(proof.ObservedAt.Add(time.Duration(latest.ReviewAfterHours) * time.Hour)), nil
}

func matchesReviewedPosition(wallet Wallet, side string, before uint64, input, output, inputMint, outputMint string) bool {
	if side == "BUY" {
		received, ok := quotes.PositiveAmount(output)
		return ok && outputMint == wallet.AssetMint && received <= math.MaxUint64-before && before+received == wallet.NVDAx
	}
	sold, ok := quotes.PositiveAmount(input)
	return side == "SELL" && ok && inputMint == wallet.AssetMint && sold < before && before-sold == wallet.NVDAx
}
