package jupiter_autotrade

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/quotes"
)

type shadowVariantPlan struct {
	Name           string      `json:"name"`
	Due            time.Time   `json:"due_at"`
	EntryCutoff    time.Time   `json:"entry_cutoff_at"`
	SignalExpiry   time.Time   `json:"signal_expires_at"`
	USDC           string      `json:"probe_usdc_raw,omitempty"`
	PriceFloorRaw  string      `json:"minimum_token_out_at_original_price,omitempty"`
	PositionPct    string      `json:"position_pct_of_snapshot_cash,omitempty"`
	Blocked        bool        `json:"blocked_by_position_limit"`
	Asset          ShadowAsset `json:"asset"`
	BaseDecisionID string      `json:"decision_id"`
}

type shadowVariantEntry struct {
	Status           string           `json:"status"`
	Pair             *shadowQuotePair `json:"pair,omitempty"`
	SignalValid      *bool            `json:"live_signal_valid_at_quote,omitempty"`
	PriceWithinLimit *bool            `json:"within_original_price_limit,omitempty"`
}

func planShadowVariants(job ResearchJob, poll ResearchPoll, comparison *shadowComparison) []shadowVariantPlan {
	if comparison.Batch.Buy == nil || comparison.Batch.Asset == nil {
		return nil
	}
	base, ok := quotes.PositiveAmount(comparison.Batch.Buy.InAmount)
	rate, validRate := parseResearchPrice(job.USDCUSD)
	cash, validCash := parseResearchAmount(job.Request.Portfolio.Cash)
	if !ok || !validRate || !validCash || cash.Sign() <= 0 {
		return nil
	}
	var maximum uint64
	for _, decision := range poll.Decisions {
		if decision.ID == comparison.Batch.ID {
			maximum = decision.BuyUSDC
			break
		}
	}
	researchExpiry := earlierResearchTime(poll.BatchExpiresAt, job.ValidUntil)
	if poll.BatchExpiresAt.IsZero() {
		researchExpiry = poll.ExpiresAt
	}
	var double uint64
	if base <= ^uint64(0)/2 {
		double = base * 2
	}
	configs := []struct {
		name   string
		delay  time.Duration
		amount uint64
	}{
		{"delay_5m", 5 * time.Minute, base}, {"delay_15m", 15 * time.Minute, base},
		{"half_size", 0, base / 2}, {"double_size", 0, double},
	}
	plans := make([]shadowVariantPlan, 0, len(configs))
	for _, config := range configs {
		due := poll.CompletedAt.Add(config.delay)
		cutoff := earlierResearchTime(due.Add(time.Minute), researchExpiry)
		if config.delay == 0 {
			cutoff = earlierResearchTime(cutoff, poll.ExpiresAt)
		}
		plan := shadowVariantPlan{Name: config.name, Due: due, EntryCutoff: cutoff, SignalExpiry: poll.ExpiresAt,
			Blocked: config.amount == 0 || config.amount > maximum,
			Asset:   *comparison.Batch.Asset, BaseDecisionID: comparison.Batch.ID}
		if config.delay > 0 {
			plan.PriceFloorRaw = comparison.Batch.Buy.OutAmount
		}
		if config.amount > 0 {
			plan.USDC = strconv.FormatUint(config.amount, 10)
			notional := new(big.Rat).Mul(researchRawUnits(config.amount, 6), rate)
			if raw, err := researchInputAmount(job, "BUY", notional); err != nil || raw != config.amount {
				plan.Blocked = true
			}
			plan.PositionPct = new(big.Rat).Mul(new(big.Rat).Quo(notional, cash), big.NewRat(100, 1)).FloatString(4)
		}
		plans = append(plans, plan)
	}
	return plans
}

// CollectShadowVariant samples one due probe or its common-horizon liquidation.
func (store *Postgres) CollectShadowVariant(ctx context.Context, market ShadowQuoter, owner string, now time.Time) (bool, error) {
	if !validStoreOwner(owner) || market == nil || now.IsZero() {
		return false, ErrStoreInvalid
	}
	now = now.UTC().Truncate(time.Microsecond)
	retryAt := now.Add(time.Minute)
	var slot, exitDue time.Time
	var plan shadowVariantPlan
	var entry *shadowVariantEntry
	err := store.pool.QueryRow(ctx, `UPDATE jupiter_research_shadow_entry_variants v SET retry_at = $3
		WHERE v.owner = $1 AND (v.slot_utc, v.name) = (
			SELECT slot_utc, name FROM jupiter_research_shadow_entry_variants
			WHERE owner = $1 AND exit_observation IS NULL AND (retry_at IS NULL OR retry_at <= $2)
				AND CASE WHEN entry_observation IS NULL THEN due_at ELSE exit_due_at END <= $2
			ORDER BY CASE WHEN entry_observation IS NULL THEN (plan->>'entry_cutoff_at')::timestamptz ELSE exit_due_at + interval '5 minutes' END <= $2,
				CASE WHEN entry_observation IS NULL THEN due_at ELSE exit_due_at END, slot_utc, name
			LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING slot_utc, exit_due_at, plan, entry_observation`, owner, now, retryAt).Scan(&slot, &exitDue, &plan, &entry)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, storeDatabaseError(err)
	}
	var exit *shadowExit
	if entry == nil {
		entry = sampleShadowVariantEntry(ctx, market, plan, now)
		if entry.Status != "entered" {
			exit = &shadowExit{Status: "no_entry"}
		}
	} else {
		exit = sampleShadowVariantExit(ctx, market, entry, exitDue, now)
	}
	tag, err := store.pool.Exec(ctx, `UPDATE jupiter_research_shadow_entry_variants
		SET entry_observation = COALESCE(entry_observation, $5::jsonb),
			exit_observation = NULLIF($6::jsonb, 'null'::jsonb), retry_at = NULL
		WHERE owner = $1 AND slot_utc = $2 AND name = $3 AND retry_at = $4 AND exit_observation IS NULL`,
		owner, slot, plan.Name, retryAt, entry, exit)
	return tag.RowsAffected() == 1, storeDatabaseError(err)
}

func sampleShadowVariantEntry(ctx context.Context, market ShadowQuoter, plan shadowVariantPlan, now time.Time) *shadowVariantEntry {
	switch {
	case plan.Blocked:
		return &shadowVariantEntry{Status: "position_limit"}
	case !plan.Due.Before(plan.EntryCutoff):
		return &shadowVariantEntry{Status: "research_expired"}
	case !XStocksResearchOpen(plan.Due):
		return &shadowVariantEntry{Status: "market_closed"}
	case !now.Before(plan.EntryCutoff):
		return &shadowVariantEntry{Status: "window_missed"}
	}
	probe, cancel := context.WithTimeout(ctx, min(plan.EntryCutoff.Sub(now), shadowPhaseTimeout))
	defer cancel()
	pair := sampleShadowQuotes(probe, market, []ShadowAsset{plan.Asset}, plan.USDC, plan.Due)[0]
	entry := &shadowVariantEntry{Status: "quote_unavailable", Pair: &pair}
	if pair.Buy.Quote == nil || !pair.Buy.Quote.ObservedAt.Before(plan.EntryCutoff) ||
		!XStocksResearchOpen(pair.Buy.Quote.ObservedAt) {
		return entry
	}
	if pair.Sell.Quote != nil && !pair.Sell.Quote.ObservedAt.Before(plan.EntryCutoff) {
		pair.LossBPS = ""
	}
	valid := pair.Buy.Quote.ObservedAt.Before(plan.SignalExpiry)
	entry.Status, entry.SignalValid = "entered", &valid
	if floor, ok := quotes.PositiveAmount(plan.PriceFloorRaw); ok {
		out, _ := quotes.PositiveAmount(pair.Buy.Quote.OutAmount)
		within := out >= floor
		entry.PriceWithinLimit = &within
	}
	return entry
}

func sampleShadowVariantExit(ctx context.Context, market ShadowQuoter, entry *shadowVariantEntry, due, now time.Time) *shadowExit {
	if entry.Status != "entered" || entry.Pair == nil || entry.Pair.Buy.Quote == nil {
		return &shadowExit{Status: "no_entry"}
	}
	deadline := due.Add(shadowExitWindow)
	if !XStocksResearchOpen(due) {
		return &shadowExit{Status: "market_closed"}
	}
	if !now.Before(deadline) {
		return &shadowExit{Status: "exit_window_missed"}
	}
	buy := entry.Pair.Buy.Quote
	probe, cancel := context.WithTimeout(ctx, min(deadline.Sub(now), shadowPhaseTimeout))
	defer cancel()
	sell := readShadowQuote(probe, market, shadowSellRequest(buy), due)
	exit := finishShadowSale(buy, sell, deadline)
	return &exit
}
