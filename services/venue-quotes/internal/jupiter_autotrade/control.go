package jupiter_autotrade

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	ManualModeEnv = "TRADINGBOT_JUPITER_MANUAL_CONFIRMATION"
	LiveModeEnv   = "TRADINGBOT_JUPITER_AUTOTRADE_ENABLED"
)

var (
	ErrReviewUnavailable = errors.New("trade approval is unavailable")
	ErrReviewPrice       = errors.New("current Jupiter quote is below the approved minimum")
)

type TradeMode struct {
	Manual   bool  `json:"manual"`
	Live     bool  `json:"live"`
	Revision int64 `json:"revision"`
}

func (mode TradeMode) Automatic() bool { return mode.Live && !mode.Manual }

func InitialTradeMode(getenv func(string) string) (TradeMode, error) {
	var mode TradeMode
	for name, field := range map[string]*bool{ManualModeEnv: &mode.Manual, LiveModeEnv: &mode.Live} {
		if value := getenv(name); value != "" {
			if value != "true" && value != "false" {
				return TradeMode{}, errors.New(name + " must be true or false")
			}
			*field = value == "true"
		}
	}
	return mode, nil
}

type Review struct {
	ID    string
	Trade Trade
	Limit PriceLimit
}

type PriceLimit struct {
	Asset       string `json:"asset"`
	MinOut      string `json:"min_out"`
	FeeLamports string `json:"fee_lamports"`
}

type ReviewResult struct {
	ID     string `json:"id"`
	Status string `json:"status"`
}

type ReviewNotice struct {
	ID          string `json:"id"`
	Side        string `json:"side"`
	Asset       string `json:"asset"`
	Symbol      string `json:"symbol"`
	InAmount    string `json:"in_amount"`
	OutAmount   string `json:"out_amount"`
	FeeLamports string `json:"fee_lamports"`
}

type Control struct {
	store *Postgres
	owner string
}

func (store *Postgres) OpenControl(ctx context.Context, owner string, defaults TradeMode) (*Control, error) {
	if !validStoreOwner(owner) {
		return nil, ErrStoreInvalid
	}
	_, err := store.pool.Exec(ctx, `INSERT INTO jupiter_trade_modes (owner, manual, live) VALUES ($1,$2,$3)
		ON CONFLICT (owner) DO NOTHING`, owner, defaults.Manual, defaults.Live)
	if err != nil {
		return nil, storeDatabaseError(err)
	}
	return &Control{store: store, owner: owner}, nil
}

func (c *Control) Mode(ctx context.Context) (TradeMode, error) {
	var mode TradeMode
	err := c.store.pool.QueryRow(ctx, `SELECT manual,live,revision FROM jupiter_trade_modes WHERE owner=$1`, c.owner).
		Scan(&mode.Manual, &mode.Live, &mode.Revision)
	return mode, storeDatabaseError(err)
}

func (c *Control) Set(ctx context.Context, field string, enabled bool) (TradeMode, error) {
	if field != "manual" && field != "live" {
		return TradeMode{}, ErrStoreInvalid
	}
	var mode TradeMode
	err := c.locked(ctx, func() error {
		query := `UPDATE jupiter_trade_modes SET ` + field + `=$2,
			revision=revision+((` + field + `<>$2)::int), updated_at=clock_timestamp()
			WHERE owner=$1 RETURNING manual,live,revision`
		err := c.store.pool.QueryRow(ctx, query, c.owner, enabled).Scan(&mode.Manual, &mode.Live, &mode.Revision)
		return storeDatabaseError(err)
	})
	return mode, err
}

// A mode change serializes with the bounded dispatch. The advisory lock holds
// no SQL transaction open during signing or submission.
func (c *Control) locked(ctx context.Context, action func() error) error {
	conn, err := c.store.pool.Acquire(ctx)
	if err != nil {
		return storeDatabaseError(err)
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtextextended('tradingbot:jupiter:trade-mode:'||$1,0))`, c.owner).Scan(&locked); err != nil {
		return storeDatabaseError(err)
	}
	if !locked {
		return ErrStoreConflict
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		if _, err := conn.Exec(cleanup, `SELECT pg_advisory_unlock(hashtextextended('tradingbot:jupiter:trade-mode:'||$1,0))`, c.owner); err != nil {
			_ = conn.Hijack().Close(cleanup)
		}
	}()
	return action()
}

func (c *Control) automatic(ctx context.Context, expected TradeMode, action func() (string, error)) (string, error) {
	status := "mode_changed"
	err := c.locked(ctx, func() error {
		mode, err := c.Mode(ctx)
		if err != nil || mode != expected || !mode.Automatic() {
			return err
		}
		status, err = action()
		return err
	})
	return status, err
}

func (c *Control) Stage(ctx context.Context, expected TradeMode, trade Trade, prepared jupiter.PreparedSwap) error {
	return c.stage(ctx, expected, trade, prepared, nil)
}

func (c *Control) stage(ctx context.Context, expected TradeMode, trade Trade, prepared jupiter.PreparedSwap, reviewExpiry *time.Time) error {
	trade, err := normalizeStoreTrade(trade)
	if err != nil || trade.Owner != c.owner || !fixedPrice(trade, prepared) {
		return ErrStoreInvalid
	}
	fee, validFee := quotes.PositiveAmount(prepared.SignatureFeeLamports)
	priority, err := strconv.ParseUint(prepared.PriorityFeeLamports, 10, 64)
	if !validFee || err != nil || fee+priority < fee {
		return ErrStoreInvalid
	}
	limit := PriceLimit{Asset: prepared.AssetMint, MinOut: prepared.MinOutAmount, FeeLamports: strconv.FormatUint(fee+priority, 10)}
	return c.locked(ctx, func() error {
		mode, err := c.Mode(ctx)
		if err != nil {
			return err
		}
		if mode != expected || !mode.Manual {
			return ErrReviewUnavailable
		}
		if _, err := c.store.pool.Exec(ctx, `UPDATE jupiter_trade_reviews SET status='expired', updated_at=clock_timestamp()
			WHERE owner=$1 AND status IN ('waiting','approved')
				AND (price_limit IS NULL OR revision<>$2 OR approved_until<=clock_timestamp()
					OR (status='waiting' AND expires_at<=clock_timestamp()))`,
			c.owner, mode.Revision); err != nil {
			return storeDatabaseError(err)
		}
		tag, err := c.store.pool.Exec(ctx, `INSERT INTO jupiter_trade_reviews (id,owner,revision,trade,price_limit,expires_at)
			SELECT $1::uuid,$2,$3,$4::jsonb,$5::jsonb,$9::timestamptz
			WHERE $6::timestamptz>clock_timestamp() AND NOT EXISTS
				(SELECT 1 FROM jupiter_autotrade_attempts WHERE owner=$2
					AND (outcome IS NULL OR slot_utc=$7 OR decision_id=$8))
			ON CONFLICT DO NOTHING`, trade.IntentID, c.owner, mode.Revision, trade, limit, trade.ExpiresAt, trade.Slot, trade.DecisionID, reviewExpiry)
		if err != nil {
			return storeDatabaseError(err)
		}
		if tag.RowsAffected() != 1 {
			return ErrReviewUnavailable
		}
		return nil
	})
}

func fixedPrice(trade Trade, prepared jupiter.PreparedSwap) bool {
	_, output := quotes.PositiveAmount(prepared.OutAmount)
	_, height := quotes.PositiveAmount(prepared.LastValidBlockHeight)
	return output && height && solana_balance.IsXStockMint(prepared.AssetMint) &&
		(trade.AssetMint == "" || trade.AssetMint == prepared.AssetMint) &&
		prepared.Owner == trade.Owner && prepared.Side == trade.Side &&
		prepared.InAmount == trade.RawAmount && prepared.SlippageBPS == 0 &&
		prepared.MinOutAmount == prepared.OutAmount && prepared.ExecutionTransport == jupiter.SolanaRPCTransport &&
		prepared.TransactionBase64 != "" && !prepared.ObservedAt.IsZero()
}

func (c *Control) review(ctx context.Context, status string) (*Review, error) {
	var review Review
	err := c.store.pool.QueryRow(ctx, `SELECT r.id::text, r.trade, r.price_limit
		FROM jupiter_trade_reviews r JOIN jupiter_trade_modes m ON r.owner=m.owner AND r.revision=m.revision
		WHERE r.owner=$1 AND r.status=$2 AND m.manual AND r.price_limit IS NOT NULL
			AND (r.status<>'waiting' OR r.expires_at IS NULL OR r.expires_at>clock_timestamp())
			AND (r.approved_until IS NULL OR r.approved_until>clock_timestamp())`, c.owner, status).
		Scan(&review.ID, &review.Trade, &review.Limit)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, storeDatabaseError(err)
	}
	return &review, nil
}

func (c *Control) Waiting(ctx context.Context) (*ReviewNotice, error) {
	waiting, err := c.review(ctx, "waiting")
	if err != nil || waiting == nil {
		return nil, err
	}
	if !waiting.Limit.valid() {
		return nil, ErrStoreUnavailable
	}
	return &ReviewNotice{
		ID: waiting.ID, Side: waiting.Trade.Side, Asset: waiting.Limit.Asset,
		Symbol: solana_balance.XStockSymbol(waiting.Limit.Asset), InAmount: waiting.Trade.RawAmount,
		OutAmount: waiting.Limit.MinOut, FeeLamports: waiting.Limit.FeeLamports,
	}, nil
}

func (limit PriceLimit) valid() bool {
	_, out := quotes.PositiveAmount(limit.MinOut)
	_, fee := quotes.PositiveAmount(limit.FeeLamports)
	return out && fee && solana_balance.IsXStockMint(limit.Asset)
}

func (c *Control) Approved(ctx context.Context) (*Review, error) { return c.review(ctx, "approved") }

func (c *Control) Decide(ctx context.Context, id string, approve bool) error {
	if !jupiter_execution.ValidID(id) {
		return ErrStoreInvalid
	}
	status := "declined"
	if approve {
		status = "approved"
	}
	return c.locked(ctx, func() error {
		tag, err := c.store.pool.Exec(ctx, `UPDATE jupiter_trade_reviews r SET status=$3, updated_at=clock_timestamp(),
			approved_until=CASE WHEN $3='approved' THEN COALESCE(r.approved_until,clock_timestamp()+interval '90 seconds') END
			FROM jupiter_trade_modes m WHERE r.id=$1 AND r.owner=$2 AND r.owner=m.owner AND r.revision=m.revision
			AND m.manual AND r.price_limit IS NOT NULL AND r.status IN ('waiting',$3)
			AND (r.status<>'waiting' OR r.expires_at IS NULL OR r.expires_at>clock_timestamp())
			AND (r.approved_until IS NULL OR r.approved_until>clock_timestamp())`, id, c.owner, status)
		if err != nil {
			return storeDatabaseError(err)
		}
		if tag.RowsAffected() != 1 {
			return ErrReviewUnavailable
		}
		return nil
	})
}

func (c *Control) Dispatch(ctx context.Context, id string, execute func(context.Context, Review) (string, error)) error {
	if !jupiter_execution.ValidID(id) || execute == nil {
		return ErrStoreInvalid
	}
	return c.locked(ctx, func() error {
		var review Review
		var approvedUntil time.Time
		err := c.store.pool.QueryRow(ctx, `UPDATE jupiter_trade_reviews r SET status='consumed', updated_at=clock_timestamp()
			FROM jupiter_trade_modes m WHERE r.id=$1 AND r.owner=$2 AND r.owner=m.owner AND r.revision=m.revision
			AND m.manual AND r.status='approved' AND r.price_limit IS NOT NULL AND r.approved_until>clock_timestamp()
			RETURNING r.id::text,r.trade,r.price_limit,r.approved_until`, id, c.owner).
			Scan(&review.ID, &review.Trade, &review.Limit, &approvedUntil)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrReviewUnavailable
		}
		if err != nil {
			return storeDatabaseError(err)
		}
		if review.Trade.Owner != c.owner || review.Trade.IntentID != review.ID || !review.Limit.valid() {
			return ErrStoreUnavailable
		}
		// Owner approval authorizes a new execution attempt with a short deadline.
		// The proposal's original research and transaction may already have expired.
		review.Trade.ExpiresAt = approvedUntil.UTC()
		result, executeErr := execute(ctx, review)
		switch result {
		case "price_limit_not_met", "candidate_rejected", "pending", OutcomeSettled, OutcomeFailed:
		default:
			result = "unavailable"
		}
		write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_, err = c.store.pool.Exec(write, `UPDATE jupiter_trade_reviews SET result=$3, updated_at=clock_timestamp()
			WHERE owner=$1 AND id=$2 AND status='consumed'`, c.owner, id, result)
		return errors.Join(executeErr, storeDatabaseError(err))
	})
}

func (c *Control) LatestResult(ctx context.Context) (*ReviewResult, error) {
	var result ReviewResult
	err := c.store.pool.QueryRow(ctx, `SELECT id::text, result FROM (
		SELECT id,coalesce(result,'unavailable') AS result,updated_at FROM jupiter_trade_reviews
			WHERE owner=$1 AND (
				(result IS NOT NULL AND updated_at>clock_timestamp()-interval '5 minutes')
				OR (result IS NULL AND status IN ('approved','consumed','expired')
					AND approved_until BETWEEN clock_timestamp()-interval '5 minutes' AND clock_timestamp()))
		UNION ALL
		SELECT id,result,finished_at FROM jupiter_manual_buy_requests
			WHERE owner=$1 AND result<>'staged' AND finished_at>clock_timestamp()-interval '5 minutes'
		) recent ORDER BY updated_at DESC,id DESC LIMIT 1`, c.owner).Scan(&result.ID, &result.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &result, storeDatabaseError(err)
}
