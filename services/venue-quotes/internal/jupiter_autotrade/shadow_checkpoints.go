package jupiter_autotrade

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/quotes"
)

const shadowCheckpointInterval = 30 * time.Minute

type shadowCheckpoint struct {
	Due         time.Time               `json:"due_at"`
	Observation *shadowCheckpointSample `json:"observation"`
}

type shadowCheckpointSample struct {
	Status      string              `json:"status"`
	SampledAt   time.Time           `json:"sampled_at"`
	Baseline    *shadowQuote        `json:"baseline,omitempty"`
	Screener    *shadowQuote        `json:"screener,omitempty"`
	Batch       *shadowQuote        `json:"batch,omitempty"`
	Control     *shadowQuote        `json:"control,omitempty"`
	EventStatus string              `json:"event_status,omitempty"`
	Events      []shadowReviewEvent `json:"events,omitempty"`
}

func (sample *shadowCheckpointSample) observations() [4]*shadowQuote {
	return [4]*shadowQuote{sample.Baseline, sample.Screener, sample.Batch, sample.Control}
}

// CollectShadowCheckpoint records the first probe that this worker can make
// in the scheduled window. A crash leaves a recoverable, expiring lease.
func (store *Postgres) CollectShadowCheckpoint(ctx context.Context, market ShadowQuoter, owner string, now time.Time, events ShadowEventSource) (bool, error) {
	if !validStoreOwner(owner) || market == nil || now.IsZero() {
		return false, ErrStoreInvalid
	}
	now = now.UTC().Truncate(time.Microsecond)
	retryAt := now.Add(time.Minute)
	var slot, due time.Time
	var after shadowAfter
	err := store.pool.QueryRow(ctx, `WITH claimed AS (
		UPDATE jupiter_research_shadow_checkpoints p SET retry_at = $3
		WHERE p.owner = $1 AND (p.slot_utc, p.due_at) = (
			SELECT slot_utc, due_at FROM jupiter_research_shadow_checkpoints
			WHERE owner = $1 AND due_at <= $2 AND observation IS NULL AND (retry_at IS NULL OR retry_at <= $2)
			ORDER BY (due_at <= $4), due_at, slot_utc LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING owner, slot_utc, due_at
	)
	SELECT c.slot_utc, c.due_at, w.after_observation FROM claimed c
	JOIN jupiter_research_shadow_windows w ON w.owner = c.owner AND w.slot_utc = c.slot_utc`,
		owner, now, retryAt, now.Add(-shadowExitWindow)).Scan(&slot, &due, &after)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, storeDatabaseError(err)
	}
	if after.Comparison == nil {
		return false, ErrStoreInvalid
	}
	sample := sampleShadowCheckpoint(ctx, market, after.Comparison, due, now, events)
	tag, err := store.pool.Exec(ctx, `UPDATE jupiter_research_shadow_checkpoints SET observation = $5::jsonb
		WHERE owner = $1 AND slot_utc = $2 AND due_at = $3 AND retry_at = $4 AND observation IS NULL`,
		owner, slot, due, retryAt, sample)
	return tag.RowsAffected() == 1, storeDatabaseError(err)
}

func sampleShadowCheckpoint(ctx context.Context, market ShadowQuoter, comparison *shadowComparison, due, now time.Time, events ShadowEventSource) shadowCheckpointSample {
	deadline := due.Add(shadowExitWindow)
	switch {
	case !XStocksResearchOpen(due):
		return shadowCheckpointSample{Status: "market_closed", SampledAt: time.Now().UTC()}
	case !now.Before(deadline):
		return shadowCheckpointSample{Status: "window_missed", SampledAt: time.Now().UTC()}
	}
	probe, cancel := context.WithTimeout(ctx, min(deadline.Sub(now), shadowPhaseTimeout))
	defer cancel()
	sample := shadowCheckpointSample{Status: "sampled"}
	observeShadowEvents(events, comparison, &sample, due)
	results := [4]**shadowQuote{&sample.Baseline, &sample.Screener, &sample.Batch, &sample.Control}
	sampled := make(map[quotes.Request]*shadowQuote, len(results))
	for i, entry := range comparison.entries() {
		if entry == nil || entry.Status != "entered" || entry.Buy == nil {
			continue
		}
		request := shadowSellRequest(entry.Buy)
		observation := sampled[request]
		if observation == nil {
			sell := readShadowQuote(probe, market, request, due)
			if sell.Quote != nil && (!sell.Quote.ObservedAt.Before(deadline) || !XStocksResearchOpen(sell.Quote.ObservedAt)) {
				sell.Status, sell.Quote, sell.Venues = "invalid_observation", nil, nil
			}
			observation = &sell
			sampled[request] = observation
		}
		*results[i] = observation
	}
	sample.SampledAt = time.Now().UTC()
	return sample
}

func shadowSellRequest(buy *quotes.Observation) quotes.Request {
	return quotes.Request{Network: quotes.SolanaMainnet, InputMint: buy.OutputMint, OutputMint: USDCMint, InAmount: buy.OutAmount}
}
