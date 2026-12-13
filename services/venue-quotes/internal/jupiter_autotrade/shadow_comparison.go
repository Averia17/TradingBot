package jupiter_autotrade

import (
	"context"
	"math/big"
	"slices"
	"strings"
	"time"

	"tradingbot/venue-quotes/internal/quotes"
)

const (
	shadowComparisonPolicy = "fixed_probe_24h_forecast_less_quote_friction_v2"
	shadowEntryWindow      = 30 * time.Second
	shadowHorizon          = 24 * time.Hour
	shadowExitWindow       = 5 * time.Minute
)

type shadowEntry struct {
	Status    string               `json:"status"`
	Asset     *ShadowAsset         `json:"asset,omitempty"`
	ID        string               `json:"decision_id,omitempty"`
	Buy       *quotes.Observation  `json:"buy,omitempty"`
	EdgeBPS   string               `json:"forecast_less_quote_friction_bps,omitempty"`
	Reference *shadowReferenceMark `json:"reference,omitempty"`
}

func (comparison *shadowComparison) entries() [4]*shadowEntry {
	return [4]*shadowEntry{&comparison.Baseline, &comparison.Screener, &comparison.Batch, comparison.Control}
}

func (comparison *shadowComparison) sampleReferences(ctx context.Context, source *ShadowReferenceSource, pairs []shadowQuotePair) {
	var targets []shadowMarkTarget
	for _, entry := range comparison.entries() {
		if entry == nil || entry.Buy == nil {
			continue
		}
		target := shadowMarkTarget{quote: entry.Buy, mark: &entry.Reference}
		for _, pair := range pairs {
			if pair.Buy.Quote == entry.Buy && pair.LossBPS != "" {
				target.opposite = pair.Sell.Quote
			}
		}
		targets = append(targets, target)
	}
	sampleShadowReferences(ctx, source, targets)
}

type shadowComparison struct {
	Policy      string             `json:"policy"`
	RunID       string             `json:"run_id"`
	ExpiresAt   time.Time          `json:"signal_expires_at"`
	EntryCutoff time.Time          `json:"entry_cutoff_at"`
	Decisions   []ResearchDecision `json:"decisions"`
	ExtraQuotes []shadowQuotePair  `json:"extra_quotes,omitempty"`
	ExitAt      time.Time          `json:"exit_at"`
	Baseline    shadowEntry        `json:"baseline"`
	Screener    shadowEntry        `json:"screener"`
	Batch       shadowEntry        `json:"batch"`
	Control     *shadowEntry       `json:"control,omitempty"`
}

type shadowForecast struct {
	asset ShadowAsset
	gross *big.Rat
}

func betterShadowScore(score *big.Rat, symbol string, best *big.Rat, bestSymbol string) bool {
	if best == nil {
		return true
	}
	order := score.Cmp(best)
	return order > 0 || order == 0 && symbol < bestSymbol
}

func compareShadowEntries(ctx context.Context, market ShadowQuoter, job ResearchJob, before shadowBefore,
	result ResearchPoll, pairs []shadowQuotePair) *shadowComparison {
	if len(result.Decisions) == 0 {
		return nil
	}
	comparison := &shadowComparison{
		Policy: shadowComparisonPolicy, RunID: result.RunID, ExpiresAt: result.ExpiresAt,
		EntryCutoff: earlierResearchTime(result.CompletedAt.Add(shadowEntryWindow), result.ExpiresAt),
		Decisions:   result.Decisions, ExitAt: result.CompletedAt.Add(shadowHorizon),
	}
	if job.NVDAx != 0 {
		comparison.Baseline.Status = "held_position"
		comparison.Screener.Status = "held_position"
		comparison.Batch.Status = "held_position"
		comparison.Control = &shadowEntry{Status: "held_position"}
		return comparison
	}
	decisions := make(map[string]ResearchDecision, len(result.Decisions))
	for _, decision := range result.Decisions {
		decisions[decision.Symbol] = decision
	}
	identities := make(map[string]string, len(job.Request.Bindings))
	for _, binding := range job.Request.Bindings {
		identities[binding.Symbol] = binding.SecurityID
	}
	decisionFor := func(asset ShadowAsset) ResearchDecision {
		if identities[asset.Symbol] != asset.SecurityID {
			return ResearchDecision{}
		}
		return decisions[asset.Symbol]
	}
	sampled := make(map[string]shadowQuotePair, len(pairs))
	for _, pair := range pairs {
		sampled[pair.Asset.Mint] = pair
	}
	budget, _ := quotes.PositiveAmount(before.USDC)
	entryBuy := func(asset ShadowAsset) *quotes.Observation {
		buy := sampled[asset.Mint].Buy.Quote
		if buy != nil && buy.ObservedAt.Before(comparison.EntryCutoff) {
			return buy
		}
		return nil
	}
	entry := func(asset ShadowAsset) shadowEntry {
		decision := decisionFor(asset)
		choice := shadowEntry{Asset: &asset, ID: decision.ID}
		switch {
		case decision.ID == "":
			choice.Status = "out_of_batch"
		case decision.Action == "HOLD":
			choice.Status = "cash"
		case decision.Action != "BUY":
			choice.Status = "action_unavailable"
		case decision.BuyUSDC < budget:
			choice.Status = "probe_exceeds_buy_allowance"
		default:
			buy := entryBuy(asset)
			choice.Status = "entry_quote_unavailable"
			if buy != nil {
				choice.Status, choice.Buy = "entered", buy
			}
		}
		return choice
	}
	comparison.Baseline = entry(before.Baseline)
	comparison.Screener.Status = "archive_unavailable"
	if before.Screening.Selected != nil {
		selected := *before.Screening.Selected
		comparison.Screener = entry(selected)
		comparison.Control = shadowControlEntry(job, selected, budget, entryBuy(selected))
	} else if before.Screening.Status == "no_candidate" {
		comparison.Screener.Status = "cash"
		comparison.Control = &shadowEntry{Status: "cash"}
	} else {
		comparison.Control = &shadowEntry{Status: "archive_unavailable"}
	}
	comparison.Batch.Status = "archive_unavailable"
	if before.Screening.Status == "archive_unavailable" {
		return comparison
	}
	comparison.Batch.Status = "cash"
	var forecasts []shadowForecast
	otherHorizons := false
	for _, candidate := range before.Screening.Candidates {
		switch candidate.Status {
		case "eligible", "no_fresh_catalyst", "no_positive_move", "market_confirmation_unavailable":
		default:
			continue
		}
		decision := decisionFor(candidate.ShadowAsset)
		forecast, ok := researchEstimate([]byte(decision.ExpectedReturnPct), false)
		if decision.Action != "BUY" || decision.BuyUSDC < budget || !ok || forecast.Sign() <= 0 {
			continue
		}
		if decision.MinHours != int(shadowHorizon/time.Hour) || decision.MaxHours != int(shadowHorizon/time.Hour) {
			otherHorizons = true
			continue
		}
		forecasts = append(forecasts, shadowForecast{candidate.ShadowAsset, forecast.Mul(forecast, big.NewRat(100, 1))})
	}
	if len(forecasts) == 0 && otherHorizons {
		comparison.Batch.Status = "forecast_horizon_unavailable"
		return comparison
	}
	slices.SortFunc(forecasts, func(a, b shadowForecast) int {
		if order := b.gross.Cmp(a.gross); order != 0 {
			return order
		}
		return strings.Compare(a.asset.Symbol, b.asset.Symbol)
	})
	var best *big.Rat
	var bestSymbol string
	var unpriced *shadowForecast
	for _, forecast := range forecasts {
		asset := forecast.asset
		// The deduction is nonnegative, so a lower ceiling cannot win.
		if !betterShadowScore(forecast.gross, asset.Symbol, best, bestSymbol) {
			break
		}
		pair, exists := sampled[asset.Mint]
		if !exists {
			pair = sampleShadowQuotes(ctx, market, []ShadowAsset{asset}, before.USDC, result.CompletedAt)[0]
			sampled[asset.Mint] = pair
			comparison.ExtraQuotes = append(comparison.ExtraQuotes, pair)
		}
		choice := entry(asset)
		if choice.Buy == nil || pair.LossBPS == "" || !pair.Sell.Quote.ObservedAt.Before(comparison.EntryCutoff) {
			if unpriced == nil {
				unpriced = &forecast
			}
			continue
		}
		edge := new(big.Rat).Set(forecast.gross)
		friction := shadowReturnBPS(before.USDC, pair.Sell.Quote.OutAmount)
		if friction.Sign() < 0 {
			edge.Add(edge, friction)
		}
		if edge.Sign() > 0 && betterShadowScore(edge, asset.Symbol, best, bestSymbol) {
			best, bestSymbol = edge, asset.Symbol
			choice.EdgeBPS = edge.FloatString(4)
			comparison.Batch = choice
		}
	}
	if unpriced != nil && betterShadowScore(unpriced.gross, unpriced.asset.Symbol, best, bestSymbol) {
		comparison.Batch = shadowEntry{Status: "candidate_quotes_incomplete"}
	}
	return comparison
}

// The control uses the archived selector and Go wallet limits. Its entry
// shares the screener's probe and time window so that only the decision differs.
func shadowControlEntry(job ResearchJob, selected ShadowAsset, budget uint64, buy *quotes.Observation) *shadowEntry {
	entry := &shadowEntry{Asset: &selected, Status: "out_of_batch"}
	if !slices.Contains(job.Request.Bindings, ResearchSecurityBinding{Symbol: selected.Symbol, SecurityID: selected.SecurityID}) {
		return entry
	}
	entry.Status = "probe_exceeds_buy_allowance"
	rate, valid := parseResearchPrice(job.USDCUSD)
	if !valid {
		return entry
	}
	usd := new(big.Rat).Mul(researchRawUnits(budget, 6), rate)
	if amount, err := researchInputAmount(job, "BUY", usd); err != nil || amount != budget {
		return entry
	}
	entry.Status = "entry_quote_unavailable"
	if buy != nil {
		entry.Status, entry.Buy = "entered", buy
	}
	return entry
}

func shadowReturnDifference(left, right string) string {
	a, validA := new(big.Rat).SetString(left)
	b, validB := new(big.Rat).SetString(right)
	if !validA || !validB {
		return ""
	}
	return new(big.Rat).Sub(a, b).FloatString(4)
}

func shadowReturnBPS(input, output string) *big.Rat {
	in, _ := new(big.Rat).SetString(input)
	out, _ := new(big.Rat).SetString(output)
	return new(big.Rat).Mul(new(big.Rat).Quo(new(big.Rat).Sub(out, in), in), big.NewRat(10_000, 1))
}
