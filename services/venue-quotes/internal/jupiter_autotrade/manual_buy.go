package jupiter_autotrade

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/quotes"
)

type ManualBuyRequest struct {
	ID        string `json:"request_id"`
	Symbol    string `json:"symbol"`
	RawAmount string `json:"raw_amount"`
}

type ManualBuy struct {
	ManualBuyRequest
	Revision  int64
	CreatedAt time.Time
	ExpiresAt time.Time
	lease     time.Time
}

const (
	ManualBuyStaged           = "staged"
	ManualBuyBlocked          = "manual_buy_blocked"
	ManualBuyPositionLimit    = "manual_buy_position_limit"
	ManualBuyRouteUnavailable = "manual_buy_route_unavailable"
	ManualBuyInsufficientCash = "manual_buy_insufficient_cash"
	ManualBuyQuoteUnavailable = "manual_buy_quote_unavailable"
	manualBuyCostLimitBPS     = 100
)

var manualBuySymbol = regexp.MustCompile(`^[A-Z][A-Z.]{0,9}$`)

func (c *Control) RequestBuy(ctx context.Context, request ManualBuyRequest) error {
	if _, ok := quotes.PositiveAmount(request.RawAmount); !ok ||
		!jupiter_execution.ValidID(request.ID) || !manualBuySymbol.MatchString(request.Symbol) {
		return ErrStoreInvalid
	}
	return c.locked(ctx, func() error {
		var existing ManualBuyRequest
		err := c.store.pool.QueryRow(ctx, `SELECT symbol,raw_amount FROM jupiter_manual_buy_requests
			WHERE id=$1 AND owner=$2`, request.ID, c.owner).Scan(&existing.Symbol, &existing.RawAmount)
		switch {
		case err == nil && existing.Symbol == request.Symbol && existing.RawAmount == request.RawAmount:
			return nil
		case err == nil:
			return ErrStoreConflict
		case !errors.Is(err, pgx.ErrNoRows):
			return storeDatabaseError(err)
		}
		tag, err := c.store.pool.Exec(ctx, `INSERT INTO jupiter_manual_buy_requests (id,owner,revision,symbol,raw_amount)
			SELECT $1,m.owner,m.revision,$3,$4 FROM jupiter_trade_modes m WHERE m.owner=$2 AND m.manual
			AND NOT EXISTS (SELECT 1 FROM jupiter_trade_reviews r WHERE r.owner=m.owner AND r.revision=m.revision
				AND r.price_limit IS NOT NULL AND r.status IN ('waiting','approved')
				AND (r.status<>'waiting' OR r.expires_at IS NULL OR r.expires_at>clock_timestamp())
				AND (r.approved_until IS NULL OR r.approved_until>clock_timestamp()))
			AND NOT EXISTS (SELECT 1 FROM jupiter_autotrade_attempts a WHERE a.owner=m.owner AND a.outcome IS NULL)
			ON CONFLICT DO NOTHING`, request.ID, c.owner, request.Symbol, request.RawAmount)
		if err != nil {
			return storeDatabaseError(err)
		}
		if tag.RowsAffected() == 0 {
			return ErrReviewUnavailable
		}
		return nil
	})
}

func (c *Control) NextManualBuy(ctx context.Context) (*ManualBuy, error) {
	// If staging committed but the worker stopped before recording the result,
	// the presence of the durable review is sufficient to finish the request.
	if _, err := c.store.pool.Exec(ctx, `UPDATE jupiter_manual_buy_requests b
		SET result=CASE WHEN EXISTS (SELECT 1 FROM jupiter_trade_reviews r WHERE r.id=b.id AND r.owner=b.owner
			AND r.trade->>'DecisionID'='manual:'||b.id::text)
			THEN 'staged' ELSE 'manual_buy_expired' END, finished_at=clock_timestamp()
		WHERE b.owner=$1 AND b.result IS NULL AND b.expires_at<=clock_timestamp()
			AND (b.lease_until IS NULL OR b.lease_until<=clock_timestamp())`, c.owner); err != nil {
		return nil, storeDatabaseError(err)
	}
	var buy ManualBuy
	err := c.store.pool.QueryRow(ctx, `UPDATE jupiter_manual_buy_requests SET lease_until=clock_timestamp()+interval '1 minute'
		WHERE owner=$1 AND result IS NULL AND expires_at>clock_timestamp()
			AND (lease_until IS NULL OR lease_until<=clock_timestamp())
		RETURNING id::text,symbol,raw_amount,revision,created_at,expires_at,lease_until`, c.owner).
		Scan(&buy.ID, &buy.Symbol, &buy.RawAmount, &buy.Revision, &buy.CreatedAt, &buy.ExpiresAt, &buy.lease)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, storeDatabaseError(err)
	}
	return &buy, nil
}

func (c *Control) FinishManualBuy(ctx context.Context, buy ManualBuy, status string) error {
	if status == ManualBuyStaged {
		status = ManualBuyQuoteUnavailable
	}
	tag, err := c.store.pool.Exec(ctx, `UPDATE jupiter_manual_buy_requests b
		SET result=CASE WHEN EXISTS (SELECT 1 FROM jupiter_trade_reviews r WHERE r.id=b.id AND r.owner=b.owner
			AND r.trade->>'DecisionID'='manual:'||b.id::text)
			THEN 'staged' ELSE $4 END, finished_at=clock_timestamp()
		WHERE b.id=$1 AND b.owner=$2 AND b.lease_until=$3 AND b.result IS NULL`,
		buy.ID, c.owner, buy.lease, status)
	if err != nil {
		return storeDatabaseError(err)
	}
	if tag.RowsAffected() == 0 {
		return ErrStoreConflict
	}
	return nil
}

// StageManualBuy prepares an exact-price review through the normal owner
// confirmation flow. It has no reservation, signing or submission step.
func (c *Control) StageManualBuy(ctx context.Context, buy ManualBuy, mint string, wallet Wallet,
	quote func(context.Context, Trade) (jupiter.PreparedSwap, error)) (string, error) {
	now := time.Now().UTC()
	if !now.Before(buy.ExpiresAt) {
		return ManualBuyBlocked, nil
	}
	mode, err := c.Mode(ctx)
	if err != nil || !mode.Manual || mode.Revision != buy.Revision {
		return ManualBuyBlocked, err
	}
	if review, err := c.Waiting(ctx); err != nil || review != nil {
		return ManualBuyBlocked, err
	}
	target, ok := wallet.forAsset(mint)
	if !ok {
		return ManualBuyPositionLimit, nil
	}
	raw, valid := quotes.PositiveAmount(buy.RawAmount)
	if !valid || raw > target.USDC {
		return ManualBuyInsufficientCash, nil
	}
	if !validWallet(target, c.owner, now) || target.SOL == 0 {
		return ManualBuyQuoteUnavailable, nil
	}
	trade := Trade{
		Owner: c.owner, AssetMint: mint, DecisionID: "manual:" + buy.ID, WalletSHA256: target.SnapshotSHA256,
		Slot: buy.CreatedAt.UTC().Truncate(time.Minute), Side: "BUY", RawAmount: buy.RawAmount,
		MaxExecutionCostBPS: manualBuyCostLimitBPS, IntentID: buy.ID,
		ReservationID: occurrenceID(c.owner, buy.ID, "manual-reservation"), ExpiresAt: buy.ExpiresAt,
	}
	prepared, err := quote(ctx, trade)
	if errors.Is(err, ErrTradeRejected) {
		return ManualBuyQuoteUnavailable, nil
	}
	if err != nil {
		return ManualBuyQuoteUnavailable, err
	}
	err = c.stage(ctx, mode, trade, prepared, &buy.ExpiresAt)
	if errors.Is(err, ErrReviewUnavailable) || errors.Is(err, ErrStoreConflict) {
		return ManualBuyBlocked, nil
	}
	if err != nil {
		return ManualBuyQuoteUnavailable, err
	}
	return ManualBuyStaged, nil
}
