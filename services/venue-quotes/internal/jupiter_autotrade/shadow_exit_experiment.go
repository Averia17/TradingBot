package jupiter_autotrade

import (
	"encoding/json"
	"math/big"
	"time"

	"tradingbot/venue-quotes/internal/quotes"
)

const (
	shadowStopLossBPS   = 200
	shadowTakeProfitBPS = 300
)

type shadowExitExperiment struct {
	Policy                  string               `json:"policy"`
	IntervalMinutes         int                  `json:"interval_minutes"`
	StopLossBPS             int                  `json:"stop_loss_bps"`
	TakeProfitBPS           int                  `json:"take_profit_bps"`
	Checkpoints             []shadowCheckpoint   `json:"checkpoints"`
	Baseline                shadowBarrierResult  `json:"baseline"`
	Screener                shadowBarrierResult  `json:"screener"`
	Batch                   shadowBarrierResult  `json:"batch"`
	Control                 *shadowBarrierResult `json:"control,omitempty"`
	ScreenerMinusControlBPS string               `json:"screener_minus_control_bps,omitempty"`
}

type shadowBarrierResult struct {
	Status         string             `json:"status"`
	Checkpoint     *time.Time         `json:"checkpoint_at,omitempty"`
	ReturnBPS      string             `json:"quoted_return_bps,omitempty"`
	BestBPS        string             `json:"best_sampled_return_bps,omitempty"`
	WorstBPS       string             `json:"worst_sampled_return_bps,omitempty"`
	Observed       int                `json:"observed_checkpoints"`
	Missing        int                `json:"missing_checkpoints"`
	Closed         int                `json:"closed_checkpoints"`
	Pending        int                `json:"pending_checkpoints"`
	EventReview    *shadowReviewEvent `json:"event_review,omitempty"`
	EventReviewBPS string             `json:"event_review_quoted_return_bps,omitempty"`
}

func shadowExitComparison(window ShadowWindow, checkpoints []shadowCheckpoint) (*shadowExitExperiment, error) {
	var after shadowAfter
	var fixed shadowOutcome
	if json.Unmarshal(window.After, &after) != nil || after.Comparison == nil ||
		len(window.Exit) != 0 && json.Unmarshal(window.Exit, &fixed) != nil {
		return nil, ErrStoreInvalid
	}
	experiment := &shadowExitExperiment{
		Policy: "first_sampled_barrier_v1", IntervalMinutes: int(shadowCheckpointInterval / time.Minute),
		StopLossBPS: shadowStopLossBPS, TakeProfitBPS: shadowTakeProfitBPS, Checkpoints: checkpoints,
	}
	results := [4]*shadowBarrierResult{&experiment.Baseline, &experiment.Screener, &experiment.Batch}
	if after.Comparison.Control != nil {
		experiment.Control = &shadowBarrierResult{}
		results[3] = experiment.Control
	}
	fixedExits := fixed.exits()
	if len(window.Exit) != 0 && fixedExits[3] == nil {
		fixedExits[3] = &shadowExit{Status: "no_entry"}
	}
	for i, entry := range after.Comparison.entries() {
		if entry != nil {
			*results[i] = evaluateShadowBarrier(entry, checkpoints, i, fixedExits[i], after.Comparison.ExitAt)
		}
	}
	if experiment.Control != nil {
		experiment.ScreenerMinusControlBPS = shadowReturnDifference(experiment.Screener.ReturnBPS, experiment.Control.ReturnBPS)
	}
	return experiment, nil
}

func evaluateShadowBarrier(entry *shadowEntry, checkpoints []shadowCheckpoint, arm int, fixed *shadowExit, horizon time.Time) shadowBarrierResult {
	if entry.Status == "cash" {
		return shadowBarrierResult{Status: "cash", ReturnBPS: "0.0000"}
	}
	if entry.Buy == nil || entry.Status != "entered" {
		return shadowBarrierResult{Status: "no_entry"}
	}
	if _, ok := quotes.PositiveAmount(entry.Buy.InAmount); !ok {
		return shadowBarrierResult{Status: "no_entry"}
	}
	result := shadowBarrierResult{Status: "pending"}
	canResolve := true
	stop, take := big.NewRat(-shadowStopLossBPS, 1), big.NewRat(shadowTakeProfitBPS, 1)
	var best, worst *big.Rat
	for _, checkpoint := range checkpoints {
		if checkpoint.Observation == nil {
			result.Pending++
			canResolve = false
			continue
		}
		if checkpoint.Observation.Status == "market_closed" {
			result.Closed++
			continue
		}
		sell := checkpoint.Observation.observations()[arm]
		if result.EventReview == nil {
			for _, review := range checkpoint.Observation.Events {
				if review.Mint == entry.Buy.OutputMint {
					result.EventReview = &review
					if validShadowCheckpointSell(sell, entry.Buy) {
						result.EventReviewBPS = shadowReturnBPS(entry.Buy.InAmount, sell.Quote.OutAmount).FloatString(4)
					}
					break
				}
			}
		}
		if !validShadowCheckpointSell(sell, entry.Buy) {
			result.Missing++
			if canResolve {
				at := checkpoint.Due.UTC()
				result.Status, result.Checkpoint = "coverage_gap", &at
				canResolve = false
			}
			continue
		}
		bps := shadowReturnBPS(entry.Buy.InAmount, sell.Quote.OutAmount)
		result.Observed++
		if best == nil || bps.Cmp(best) > 0 {
			best = bps
		}
		if worst == nil || bps.Cmp(worst) < 0 {
			worst = bps
		}
		if canResolve && (bps.Cmp(stop) <= 0 || bps.Cmp(take) >= 0) {
			at := checkpoint.Due.UTC()
			result.Status, result.Checkpoint, result.ReturnBPS = "take_profit", &at, bps.FloatString(4)
			if bps.Cmp(stop) <= 0 {
				result.Status = "stop_loss"
			}
			canResolve = false
		}
	}
	if best != nil {
		result.BestBPS, result.WorstBPS = best.FloatString(4), worst.FloatString(4)
	}
	if canResolve && fixed != nil && fixed.Status != "" {
		result.Status, result.Checkpoint = "horizon_unavailable", &horizon
		if fixed.Status == "observed" {
			result.Status, result.ReturnBPS = "time_limit", fixed.ReturnBPS
		}
	}
	return result
}

func validShadowCheckpointSell(sell *shadowQuote, buy *quotes.Observation) bool {
	if sell == nil || sell.Quote == nil || sell.Status != "available" || sell.Quote.Request != shadowSellRequest(buy) {
		return false
	}
	_, valid := quotes.PositiveAmount(sell.Quote.OutAmount)
	return valid
}
