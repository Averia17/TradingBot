package jupiter_autotrade

import (
	"encoding/json"
	"math/big"
	"slices"
	"time"
)

type ShadowSummary struct {
	Version       string                             `json:"schema_version"`
	Scope         string                             `json:"scope"`
	Windows       int                                `json:"windows"`
	FirstSlot     *time.Time                         `json:"first_slot_utc,omitempty"`
	LastSlot      *time.Time                         `json:"last_slot_utc,omitempty"`
	Costs         string                             `json:"costs"`
	Comparisons   map[string]shadowPairSummary       `json:"comparisons"`
	ModelUsage    ShadowModelUsage                   `json:"recorded_model_usage"`
	UsageReceipts int                                `json:"model_usage_receipts"`
	Confidence    map[string]shadowConfidenceSummary `json:"batch_24h_confidence"`
}

type shadowConfidenceSummary struct {
	Observed int `json:"observed"`
	Positive int `json:"positive_quoted_returns"`
}

type shadowPairSummary struct {
	Eligible    int    `json:"eligible_windows"`
	Paired      int    `json:"paired_windows"`
	Independent int    `json:"paired_nonoverlapping_windows"`
	Positive    int    `json:"positive_deltas"`
	Negative    int    `json:"negative_deltas"`
	MeanBPS     string `json:"mean_delta_bps,omitempty"`
	MedianBPS   string `json:"median_delta_bps,omitempty"`
	MeanUSDC    string `json:"mean_delta_usdc,omitempty"`
}

type shadowPair struct {
	values []*big.Rat
	pnl    []*big.Rat
	stats  shadowPairSummary
}

// SummarizeShadowWindows describes paired indicative outcomes. It does not
// turn overlapping opportunity probes into a compounded account history.
func SummarizeShadowWindows(windows []ShadowWindow) (ShadowSummary, error) {
	report := ShadowSummary{Version: "1.0", Scope: "indicative_opportunities", Windows: len(windows),
		Costs: "includes_quoted_prices_excludes_network_and_operating_costs", Comparisons: make(map[string]shadowPairSummary),
		Confidence: make(map[string]shadowConfidenceSummary)}
	pairs := make(map[string]*shadowPair)
	for _, name := range []string{"screener_vs_control_24h", "screener_vs_control_barriers", "batch_barriers_vs_24h",
		"batch_filing_review_vs_24h", "delay_5m", "delay_5m_research_only", "delay_15m", "delay_15m_research_only",
		"delay_5m_price_limit", "delay_15m_price_limit", "half_size", "double_size"} {
		pairs[name] = &shadowPair{}
	}
	ordered := slices.Clone(windows)
	slices.SortFunc(ordered, func(a, b ShadowWindow) int { return a.Slot.Compare(b.Slot) })
	if len(ordered) > 0 {
		first, last := ordered[0].Slot, ordered[len(ordered)-1].Slot
		report.FirstSlot, report.LastSlot = &first, &last
	}
	var nextIndependent time.Time
	for _, window := range ordered {
		var fixed shadowOutcome
		var after shadowAfter
		var variants []struct {
			Plan  shadowVariantPlan   `json:"plan"`
			Entry *shadowVariantEntry `json:"entry"`
			Exit  *shadowExit         `json:"exit"`
		}
		if len(window.After) > 0 && json.Unmarshal(window.After, &after) != nil ||
			len(window.Exit) > 0 && json.Unmarshal(window.Exit, &fixed) != nil ||
			len(window.EntryExperiments) > 0 && json.Unmarshal(window.EntryExperiments, &variants) != nil {
			return ShadowSummary{}, ErrStoreInvalid
		}
		if after.Comparison == nil {
			continue
		}
		if after.Usage != nil {
			if after.Usage.InputTokens > ^uint64(0)-report.ModelUsage.InputTokens ||
				after.Usage.OutputTokens > ^uint64(0)-report.ModelUsage.OutputTokens {
				return ShadowSummary{}, ErrStoreInvalid
			}
			report.ModelUsage.InputTokens += after.Usage.InputTokens
			report.ModelUsage.OutputTokens += after.Usage.OutputTokens
			report.ModelUsage.MissingUsage += after.Usage.MissingUsage
			report.UsageReceipts++
		}
		comparison := after.Comparison
		recordShadowConfidence(report.Confidence, comparison, fixed.Batch)
		independent := !window.Slot.Before(nextIndependent)
		if independent {
			nextIndependent = comparison.ExitAt.Add(shadowExitWindow)
		}
		if comparison.Control != nil {
			pairs["screener_vs_control_24h"].add(fixed.ScreenerMinusControlBPS, "", independent)
		}
		if position := window.ExitExperiment; position != nil {
			if position.Control != nil {
				pairs["screener_vs_control_barriers"].add(position.ScreenerMinusControlBPS, "", independent)
			}
			if comparison.Batch.Buy != nil {
				pairs["batch_barriers_vs_24h"].add(shadowReturnDifference(position.Batch.ReturnBPS, fixed.Batch.ReturnBPS), "", independent)
				if position.Batch.EventReview != nil {
					pairs["batch_filing_review_vs_24h"].add(shadowReturnDifference(position.Batch.EventReviewBPS, fixed.Batch.ReturnBPS), "", independent)
				}
			}
		}
		for _, trial := range variants {
			name := trial.Plan.Name
			if limit := pairs[name+"_price_limit"]; limit != nil {
				var bps, pnl string
				if trial.Entry != nil && trial.Entry.SignalValid != nil {
					switch {
					case !*trial.Entry.SignalValid || trial.Entry.PriceWithinLimit != nil && !*trial.Entry.PriceWithinLimit:
						bps, pnl = "0", "0"
					case trial.Entry.PriceWithinLimit != nil && trial.Exit != nil:
						bps, pnl = trial.Exit.ReturnBPS, trial.Exit.DeltaUSDC
					}
				} else if !trial.Plan.Due.Before(trial.Plan.SignalExpiry) {
					bps, pnl = "0", "0"
				}
				limit.add(shadowReturnDifference(bps, fixed.Batch.ReturnBPS),
					shadowReturnDifference(pnl, fixed.Batch.DeltaUSDC), independent)
			}
			if trial.Entry != nil && trial.Entry.SignalValid != nil && !*trial.Entry.SignalValid && (name == "delay_5m" || name == "delay_15m") {
				name += "_research_only"
			}
			pair := pairs[name]
			if pair == nil {
				return ShadowSummary{}, ErrStoreInvalid
			}
			if trial.Exit == nil {
				pair.add("", "", independent)
			} else {
				pair.add(shadowReturnDifference(trial.Exit.ReturnBPS, fixed.Batch.ReturnBPS),
					shadowReturnDifference(trial.Exit.DeltaUSDC, fixed.Batch.DeltaUSDC), independent)
			}
		}
	}
	for name, pair := range pairs {
		report.Comparisons[name] = pair.result()
	}
	return report, nil
}

func recordShadowConfidence(bins map[string]shadowConfidenceSummary, comparison *shadowComparison, outcome shadowExit) {
	if comparison.Batch.Buy == nil || outcome.Status != "observed" {
		return
	}
	for _, decision := range comparison.Decisions {
		if decision.ID != comparison.Batch.ID || decision.MinHours != 24 || decision.MaxHours != 24 {
			continue
		}
		confidence, ok := researchEstimate([]byte(decision.Confidence), false)
		realized, validReturn := new(big.Rat).SetString(outcome.ReturnBPS)
		if !ok || !validReturn || confidence.Sign() < 0 || confidence.Cmp(big.NewRat(1, 1)) > 0 {
			return
		}
		bin := "below_0.50"
		if confidence.Cmp(big.NewRat(4, 5)) >= 0 {
			bin = "0.80_to_1.00"
		} else if confidence.Cmp(big.NewRat(1, 2)) >= 0 {
			bin = "0.50_to_below_0.80"
		}
		counts := bins[bin]
		counts.Observed++
		if realized.Sign() > 0 {
			counts.Positive++
		}
		bins[bin] = counts
		return
	}
}

func (pair *shadowPair) add(delta, pnl string, independent bool) {
	pair.stats.Eligible++
	value, ok := new(big.Rat).SetString(delta)
	if !ok {
		return
	}
	pair.values = append(pair.values, value)
	pair.stats.Paired++
	if independent {
		pair.stats.Independent++
	}
	switch value.Sign() {
	case -1:
		pair.stats.Negative++
	case 1:
		pair.stats.Positive++
	}
	if amount, ok := new(big.Rat).SetString(pnl); ok {
		pair.pnl = append(pair.pnl, amount)
	}
}

func (pair *shadowPair) result() shadowPairSummary {
	stats := pair.stats
	if n := len(pair.values); n > 0 {
		slices.SortFunc(pair.values, (*big.Rat).Cmp)
		median := new(big.Rat).Add(pair.values[(n-1)/2], pair.values[n/2])
		stats.MeanBPS = meanShadow(pair.values).FloatString(4)
		stats.MedianBPS = median.Quo(median, big.NewRat(2, 1)).FloatString(4)
	}
	if len(pair.pnl) > 0 {
		mean := meanShadow(pair.pnl)
		stats.MeanUSDC = mean.Quo(mean, big.NewRat(1_000_000, 1)).FloatString(6)
	}
	return stats
}

func meanShadow(values []*big.Rat) *big.Rat {
	sum := new(big.Rat)
	for _, value := range values {
		sum.Add(sum, value)
	}
	return sum.Quo(sum, big.NewRat(int64(len(values)), 1))
}
