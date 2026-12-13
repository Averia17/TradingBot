package jupiter_autotrade

import (
	"context"
	"errors"
	"math/big"
	"time"

	"github.com/jackc/pgx/v5"

	"tradingbot/venue-quotes/internal/quotes"
)

type shadowExit struct {
	Status      string               `json:"status"`
	Sell        *shadowQuote         `json:"sell,omitempty"`
	DeltaUSDC   string               `json:"quoted_pnl_usdc_raw,omitempty"`
	ReturnBPS   string               `json:"quoted_return_bps,omitempty"`
	Reference   *shadowReferenceMark `json:"reference,omitempty"`
	Attribution *shadowAttribution   `json:"attribution,omitempty"`
}

type shadowOutcome struct {
	SampledAt               time.Time   `json:"sampled_at"`
	Baseline                shadowExit  `json:"baseline"`
	Screener                shadowExit  `json:"screener"`
	Batch                   shadowExit  `json:"batch"`
	Control                 *shadowExit `json:"control,omitempty"`
	ScreenerMinusControlBPS string      `json:"screener_minus_control_bps,omitempty"`
}

func (outcome *shadowOutcome) exits() [4]*shadowExit {
	return [4]*shadowExit{&outcome.Baseline, &outcome.Screener, &outcome.Batch, outcome.Control}
}

// CollectShadowOutcome claims one due window. The lease permits recovery after
// a process crash without holding a database transaction during market calls.
func (store *Postgres) CollectShadowOutcome(ctx context.Context, market ShadowQuoter, owner string, now time.Time, reference *ShadowReferenceSource) (bool, error) {
	if !validStoreOwner(owner) || market == nil || now.IsZero() {
		return false, ErrStoreInvalid
	}
	now = now.UTC().Truncate(time.Microsecond)
	retryAt := now.Add(time.Minute)
	var slot time.Time
	var after shadowAfter
	var due time.Time
	err := store.pool.QueryRow(ctx, `UPDATE jupiter_research_shadow_windows
		SET exit_retry_at = $3
		WHERE owner = $1 AND slot_utc = (
			SELECT slot_utc FROM jupiter_research_shadow_windows
			WHERE owner = $1 AND exit_due_at <= $2 AND exit_observation IS NULL
				AND (exit_retry_at IS NULL OR exit_retry_at <= $2)
			ORDER BY exit_due_at LIMIT 1 FOR UPDATE SKIP LOCKED)
		RETURNING slot_utc, after_observation, exit_due_at`, owner, now, retryAt).Scan(&slot, &after, &due)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, storeDatabaseError(err)
	}
	if after.Comparison == nil {
		return false, ErrStoreInvalid
	}
	deadline := due.Add(shadowExitWindow)
	probe, cancel := context.WithTimeout(ctx, min(deadline.Sub(now), shadowPhaseTimeout))
	defer cancel()
	sampled := make(map[quotes.Request]shadowQuote, 4)
	exit := func(entry shadowEntry) shadowExit {
		if entry.Status == "cash" {
			return shadowExit{Status: "cash", DeltaUSDC: "0", ReturnBPS: "0.0000"}
		}
		if entry.Status != "entered" || entry.Buy == nil {
			return shadowExit{Status: "no_entry"}
		}
		if !XStocksResearchOpen(due) {
			return shadowExit{Status: "market_closed"}
		}
		if !now.Before(deadline) {
			return shadowExit{Status: "exit_window_missed"}
		}
		buy := entry.Buy
		if _, ok := quotes.PositiveAmount(buy.InAmount); !ok {
			return shadowExit{Status: "no_entry"}
		}
		request := shadowSellRequest(buy)
		sell, exists := sampled[request]
		if !exists {
			sell = readShadowQuote(probe, market, request, due)
			sampled[request] = sell
		}
		return finishShadowSale(buy, sell, deadline)
	}
	outcome := shadowOutcome{
		Baseline: exit(after.Comparison.Baseline), Screener: exit(after.Comparison.Screener), Batch: exit(after.Comparison.Batch),
	}
	if after.Comparison.Control != nil {
		control := exit(*after.Comparison.Control)
		outcome.Control = &control
		outcome.ScreenerMinusControlBPS = shadowReturnDifference(outcome.Screener.ReturnBPS, control.ReturnBPS)
	}
	if reference != nil {
		outcome.sampleReferences(ctx, market, reference, after.Comparison, due, deadline, now)
	}
	outcome.SampledAt = time.Now().UTC()
	tag, err := store.pool.Exec(ctx, `UPDATE jupiter_research_shadow_windows SET exit_observation = $4::jsonb
		WHERE owner = $1 AND slot_utc = $2 AND exit_retry_at = $3 AND exit_observation IS NULL`, owner, slot, retryAt, outcome)
	return tag.RowsAffected() == 1, storeDatabaseError(err)
}

func finishShadowSale(buy *quotes.Observation, sell shadowQuote, deadline time.Time) shadowExit {
	if sell.Quote == nil {
		return shadowExit{Status: "exit_quote_unavailable", Sell: &sell}
	}
	if !sell.Quote.ObservedAt.Before(deadline) || !XStocksResearchOpen(sell.Quote.ObservedAt) {
		return shadowExit{Status: "exit_window_missed", Sell: &sell}
	}
	inputRaw, validBuy := quotes.PositiveAmount(buy.InAmount)
	outputRaw, validSell := quotes.PositiveAmount(sell.Quote.OutAmount)
	if !validBuy || !validSell {
		return shadowExit{Status: "exit_quote_unavailable", Sell: &sell}
	}
	input, output := new(big.Int).SetUint64(inputRaw), new(big.Int).SetUint64(outputRaw)
	return shadowExit{Status: "observed", Sell: &sell, DeltaUSDC: output.Sub(output, input).String(),
		ReturnBPS: shadowReturnBPS(buy.InAmount, sell.Quote.OutAmount).FloatString(4)}
}

func (outcome *shadowOutcome) sampleReferences(ctx context.Context, market ShadowQuoter, source *ShadowReferenceSource,
	comparison *shadowComparison, due, deadline, now time.Time) {
	results := outcome.exits()
	entries := comparison.entries()
	paired := make(map[*quotes.Observation]*quotes.Observation, len(results))
	var targets []shadowMarkTarget
	opposites, cancel := context.WithTimeout(ctx, min(5*time.Second, deadline.Sub(now)))
	for i, exit := range results {
		if exit == nil || exit.Status != "observed" || entries[i].Reference == nil {
			continue
		}
		sell := exit.Sell.Quote
		ask, exists := paired[sell]
		if !exists && shadowRegularSession(sell.ObservedAt) && entries[i].Reference.Status == "available" {
			request := quotes.Request{Network: quotes.SolanaMainnet, InputMint: USDCMint,
				OutputMint: sell.InputMint, InAmount: sell.OutAmount}
			observed := readShadowQuote(opposites, market, request, due)
			if observed.Quote != nil && observed.Quote.ObservedAt.Before(deadline) {
				ask = observed.Quote
			}
			paired[sell] = ask
		}
		targets = append(targets, shadowMarkTarget{quote: sell, opposite: ask, mark: &exit.Reference})
	}
	cancel()
	marks, cancelMarks := context.WithTimeout(ctx, 5*time.Second)
	sampleShadowReferences(marks, source, targets)
	cancelMarks()
	for i, exit := range results {
		if exit != nil && exit.Reference != nil {
			exit.Attribution = attributeShadowTrade(entries[i].Buy, exit.Sell.Quote, entries[i].Reference, exit.Reference)
		}
	}
}
