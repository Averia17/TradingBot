package jupiter_autotrade

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"tradingbot/venue-quotes/internal/solana_balance"
)

var researchCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

type researchResultReceipt struct {
	ID          string    `json:"job_id"`
	Status      string    `json:"status"`
	Attempt     int       `json:"attempt"`
	CompletedAt time.Time `json:"completed_at"`
	Result      struct {
		Version  string                       `json:"result_schema_version"`
		Batch    researchBatch                `json:"batch"`
		Reports  map[string]map[string]string `json:"reports"`
		Metadata researchMetadata             `json:"metadata"`
	} `json:"result"`
}

type researchMetadata struct {
	SourceMode          string             `json:"source_mode"`
	AlphaMeasured       *bool              `json:"alpha_measured"`
	IntradayPITVerified *bool              `json:"intraday_pit_verified"`
	Calls               int                `json:"llm_calls"`
	InputTokens         *uint64            `json:"input_tokens"`
	OutputTokens        *uint64            `json:"output_tokens"`
	MissingUsage        *uint64            `json:"missing_usage_calls"`
	USDCost             json.RawMessage    `json:"usd_cost"`
	Provenance          researchProvenance `json:"provenance"`
	PortfolioTradeRisk  json.RawMessage    `json:"portfolio_trade_risk,omitempty"`
}

type researchProvenance struct {
	JobID                   string                    `json:"job_id"`
	Attempt                 int                       `json:"attempt"`
	PolicyVersion           string                    `json:"policy_version"`
	DataManifest            ResearchReference         `json:"data_manifest"`
	IdentityRegistry        ResearchReference         `json:"identity_registry"`
	Bindings                []ResearchSecurityBinding `json:"security_bindings"`
	WorkerVersion           string                    `json:"worker_version"`
	UpstreamVersion         string                    `json:"upstream_version"`
	UpstreamSHA             string                    `json:"upstream_sha"`
	ConfigSHA256            string                    `json:"config_sha256"`
	ModelID                 string                    `json:"model_id"`
	ModelProvider           string                    `json:"model_provider"`
	ArchiveSourceMode       string                    `json:"archive_source_mode"`
	ProjectedSnapshotSHA256 string                    `json:"projected_snapshot_sha256"`
}

type researchBatch struct {
	Version    string            `json:"schema_version"`
	Mode       string            `json:"execution_mode"`
	RunID      string            `json:"run_id"`
	SnapshotID string            `json:"portfolio_snapshot_id"`
	AsOf       time.Time         `json:"as_of"`
	CreatedAt  time.Time         `json:"created_at"`
	ExpiresAt  time.Time         `json:"expires_at"`
	Evidence   map[string]string `json:"evidence_hashes"`
	Intents    []researchIntent  `json:"intents"`
}

type researchIntent struct {
	Symbol      string          `json:"symbol"`
	Action      string          `json:"action"`
	NotionalUSD string          `json:"notional_usd"`
	Confidence  json.RawMessage `json:"confidence"`
	Expected    json.RawMessage `json:"expected_return_pct"`
	Horizon     struct {
		Min         int  `json:"min_hours"`
		Max         int  `json:"max_hours"`
		ReviewHours *int `json:"review_after_hours,omitempty"`
	} `json:"horizon"`
	Thesis       []string      `json:"thesis"`
	Invalidation []string      `json:"invalidation_conditions"`
	Evidence     []string      `json:"evidence_ids"`
	CostBPS      *int          `json:"max_execution_cost_bps"`
	FollowUp     *FollowUpPlan `json:"follow_up,omitempty"`
	HoldWatch    *HoldWatch    `json:"hold_watch,omitempty"`
	ID           string        `json:"decision_id"`
}

func checkResearchResult(job ResearchJob, created time.Time, receipt researchResultReceipt, now time.Time, maxAge time.Duration) (ResearchPoll, error) {
	selected, ok := job.executionBinding()
	if !ok {
		return ResearchPoll{}, ErrResearchResultInvalid
	}
	batch := receipt.Result.Batch
	expires := earlierResearchTime(batch.ExpiresAt, earlierResearchTime(job.ValidUntil, batch.AsOf.Add(maxAge))).UTC()
	if receipt.ID != job.ID || receipt.Status != "completed" || receipt.Attempt < 1 || receipt.Attempt > 3 ||
		receipt.CompletedAt.Before(created) || receipt.CompletedAt.After(now) ||
		receipt.Result.Version != "0.4" || !preparedResearchProvenance(job, receipt.Attempt, receipt.Result.Metadata) ||
		batch.Version != "0.1" || batch.Mode != "research" || !researchUUIDPattern.MatchString(batch.RunID) ||
		batch.SnapshotID != job.Request.Portfolio.ID || !batch.AsOf.Equal(job.Request.Portfolio.AsOf) ||
		batch.CreatedAt.Before(created) || batch.CreatedAt.After(receipt.CompletedAt) || !now.Before(expires) ||
		len(batch.Intents) != len(job.Request.RequestedSymbols) ||
		!validResearchReports(job.Request.RequestedSymbols, batch.Evidence, receipt.Result.Reports) {
		return ResearchPoll{}, ErrResearchResultInvalid
	}
	seen := make(map[string]bool, len(batch.Intents))
	ids := make(map[string]bool, len(batch.Intents))
	ranks := map[int]bool{}
	var intent researchIntent
	var actionable researchIntent
	var watchingBreakout bool
	portfolio := job.Request.StrategyProfile == portfolioStrategy
	for _, candidate := range batch.Intents {
		if _, requested := receipt.Result.Reports[candidate.Symbol]; !requested || seen[candidate.Symbol] ||
			ids[candidate.ID] || !checkedResearchIntent(candidate, batch.Evidence, !portfolio) ||
			candidate.FollowUp != nil && (!portfolio || job.Request.FollowUpObservation != nil ||
				candidate.Action == "SELL" || !candidate.FollowUp.valid()) {
			return ResearchPoll{}, ErrResearchResultInvalid
		}
		if candidate.FollowUp != nil && candidate.FollowUp.TriggerSource() == IntradayBreakout {
			if job.NVDAx != 0 || candidate.FollowUp.IntervalSeconds < 60 {
				return ResearchPoll{}, ErrResearchResultInvalid
			}
			watchingBreakout = true
		}
		if watch := candidate.HoldWatch; watch != nil {
			if !portfolio || job.Request.FollowUpObservation != nil || len(candidate.Evidence) == 0 ||
				watch.Rank < 1 || watch.Rank > 5 || ranks[watch.Rank] ||
				watch.ExpiresAfterSeconds < 1 || watch.ExpiresAfterSeconds > 3600 ||
				strings.TrimSpace(watch.Confirmation) == "" || utf8.RuneCountInString(watch.Confirmation) > 240 {
				return ResearchPoll{}, ErrResearchResultInvalid
			}
			ranks[watch.Rank] = true
		}
		seen[candidate.Symbol], ids[candidate.ID] = true, true
		if candidate.Symbol == selected.Symbol {
			intent = candidate
		}
		if portfolio && candidate.Action != "HOLD" {
			if actionable.ID != "" || (job.NVDAx != 0 && candidate.Symbol != selected.Symbol && job.mintForSymbol(candidate.Symbol) != "") {
				return ResearchPoll{}, ErrResearchResultInvalid
			}
			actionable = candidate
		}
	}
	if actionable.ID != "" {
		if len(ranks) != 0 || watchingBreakout {
			return ResearchPoll{}, ErrResearchResultInvalid
		}
		intent = actionable
	}
	for rank := 1; rank <= len(ranks); rank++ {
		if !ranks[rank] {
			return ResearchPoll{}, ErrResearchResultInvalid
		}
	}
	var reviewHours int
	if intent.Horizon.ReviewHours != nil {
		reviewHours = *intent.Horizon.ReviewHours
	}
	if portfolio && reviewHours == 0 && (intent.Action == "BUY" || intent.Action == "ADD" ||
		intent.Action == "REDUCE" || (intent.Action == "HOLD" && job.NVDAx != 0)) {
		return ResearchPoll{}, ErrResearchResultInvalid
	}
	notional, valid := parseResearchAmount(intent.NotionalUSD)
	if !valid {
		return ResearchPoll{}, ErrResearchResultInvalid
	}
	blocked := portfolio && intent.Action != "HOLD" && job.mintForSymbol(intent.Symbol) == ""
	var raw uint64
	if !blocked {
		var err error
		raw, err = researchInputAmount(job, intent.Action, notional)
		if err != nil {
			return ResearchPoll{}, err
		}
	}
	result := ResearchPoll{Status: "completed", Action: intent.Action, DecisionID: intent.ID, CompletedAt: receipt.CompletedAt.UTC(),
		RunID: batch.RunID, ExpiresAt: expires, BatchExpiresAt: batch.ExpiresAt.UTC(),
		Decisions: make([]ResearchDecision, 0, len(batch.Intents)),
		Usage: &ShadowModelUsage{*receipt.Result.Metadata.InputTokens, *receipt.Result.Metadata.OutputTokens,
			*receipt.Result.Metadata.MissingUsage}}
	for _, candidate := range batch.Intents {
		decision := ResearchDecision{Symbol: candidate.Symbol, ID: candidate.ID, Action: candidate.Action,
			MinHours: candidate.Horizon.Min, MaxHours: candidate.Horizon.Max,
			NotionalUSD: candidate.NotionalUSD, Summary: candidate.Thesis[0],
			Invalidation: candidate.Invalidation, FollowUp: candidate.FollowUp,
			HoldWatch:        candidate.HoldWatch,
			RouteUnavailable: portfolio && job.mintForSymbol(candidate.Symbol) == ""}
		if expected := strings.TrimSpace(string(candidate.Expected)); expected != "null" {
			decision.ExpectedReturnPct = expected
		}
		if confidence := strings.TrimSpace(string(candidate.Confidence)); confidence != "null" {
			decision.Confidence = confidence
		}
		if candidate.Action == "BUY" && !decision.RouteUnavailable {
			if amount, ok := parseResearchAmount(candidate.NotionalUSD); ok {
				decision.BuyUSDC, _ = researchInputAmount(job, candidate.Action, amount)
			}
		}
		result.Decisions = append(result.Decisions, decision)
	}
	if raw > 0 || intent.Action == "HOLD" {
		var amount string
		if raw > 0 {
			amount = strconv.FormatUint(raw, 10)
		}
		result.Signal = &Signal{ID: intent.ID, Owner: job.Owner, SnapshotSHA256: job.SnapshotSHA256,
			Side: intent.Action, RawAmount: amount, ExpiresAt: expires, MaxExecutionCostBPS: uint16(*intent.CostBPS)}
		if portfolio && intent.Action != "HOLD" {
			result.Signal.AssetMint = job.mintForSymbol(intent.Symbol)
		}
		if portfolio {
			result.Signal.ReviewAfterHours = reviewHours
		}
	}
	return result, nil
}

func preparedResearchProvenance(job ResearchJob, attempt int, metadata researchMetadata) bool {
	p := metadata.Provenance
	return metadata.SourceMode == "prepared_archive_research" && metadata.Calls == 1 &&
		metadata.AlphaMeasured != nil && !*metadata.AlphaMeasured &&
		metadata.IntradayPITVerified != nil && !*metadata.IntradayPITVerified &&
		metadata.InputTokens != nil && metadata.OutputTokens != nil && metadata.MissingUsage != nil &&
		(*metadata.MissingUsage == 0 || (*metadata.MissingUsage == 1 && *metadata.InputTokens == 0 && *metadata.OutputTokens == 0)) &&
		bytes.Equal(bytes.TrimSpace(metadata.USDCost), []byte("null")) &&
		p.JobID == job.ID && p.Attempt == attempt && p.PolicyVersion == job.Request.PolicyVersion &&
		p.DataManifest == job.Request.DataManifest && p.IdentityRegistry == job.Request.IdentityRegistry &&
		slices.Equal(p.Bindings, job.Request.Bindings) && p.ArchiveSourceMode == "local_archive" &&
		researchHashPattern.MatchString(p.ProjectedSnapshotSHA256) && researchHashPattern.MatchString(p.ConfigSHA256) &&
		researchCommitPattern.MatchString(p.UpstreamSHA) && researchIDPattern.MatchString(p.UpstreamVersion) &&
		researchIDPattern.MatchString(p.WorkerVersion) && (p.ModelProvider == "openai" || p.ModelProvider == "chatgpt") &&
		p.ModelID != "scripted-offline-v1" && researchIDPattern.MatchString(p.ModelID)
}

func validResearchReports(symbols []string, evidence map[string]string, reports map[string]map[string]string) bool {
	if len(reports) != len(symbols) || len(evidence) != 3*len(symbols) {
		return false
	}
	for _, symbol := range symbols {
		bySymbol := reports[symbol]
		if len(bySymbol) != 3 {
			return false
		}
		for _, field := range []string{"market_report", "news_report", "fundamentals_report"} {
			text := bySymbol[field]
			if strings.TrimSpace(text) == "" || evidence[symbol+":"+field] != fmt.Sprintf("%x", sha256.Sum256([]byte(text))) {
				return false
			}
		}
	}
	return true
}

func checkedResearchIntent(intent researchIntent, evidence map[string]string, swing bool) bool {
	notional, validNotional := parseResearchAmount(intent.NotionalUSD)
	if !researchUUIDPattern.MatchString(intent.ID) ||
		!validNotional || !slices.Contains([]string{"BUY", "SELL", "HOLD", "ADD", "REDUCE"}, intent.Action) ||
		(intent.Action == "HOLD" && notional.Sign() != 0) || (intent.Action != "HOLD" && notional.Sign() <= 0) ||
		intent.Horizon.Min < 1 || intent.Horizon.Max < intent.Horizon.Min ||
		(intent.Horizon.ReviewHours != nil && (*intent.Horizon.ReviewHours < 1 || *intent.Horizon.ReviewHours > 8760)) ||
		len(intent.Thesis) == 0 || len(intent.Invalidation) == 0 ||
		intent.CostBPS == nil || *intent.CostBPS < 0 || *intent.CostBPS > 1000 {
		return false
	}
	if swing && (intent.Action == "BUY" || intent.Action == "ADD") && intent.Horizon.Max > 72 {
		return false
	}
	for _, field := range [][]string{intent.Thesis, intent.Invalidation} {
		for _, text := range field {
			if strings.TrimSpace(text) == "" {
				return false
			}
		}
	}
	for _, key := range intent.Evidence {
		if evidence[key] == "" {
			return false
		}
	}
	confidence, confidenceOK := researchEstimate(intent.Confidence, intent.Action == "HOLD")
	_, expectedOK := researchEstimate(intent.Expected, intent.Action == "HOLD")
	return confidenceOK && expectedOK &&
		(confidence == nil || (confidence.Sign() >= 0 && confidence.Cmp(big.NewRat(1, 1)) <= 0)) &&
		(intent.Action == "HOLD" || len(intent.Evidence) > 0)
}

func researchEstimate(raw json.RawMessage, allowNull bool) (*big.Rat, bool) {
	val := strings.TrimSpace(string(raw))
	if val == "null" {
		return nil, allowNull
	}
	if val == "" || len(val) > 64 || !(val[0] == '-' || (val[0] >= '0' && val[0] <= '9')) {
		return nil, false
	}
	if i := strings.IndexAny(val, "eE"); i >= 0 {
		exp, err := strconv.Atoi(val[i+1:])
		if err != nil || exp < -400 || exp > 400 {
			return nil, false
		}
	}
	return new(big.Rat).SetString(val)
}

func researchInputAmount(job ResearchJob, action string, notional *big.Rat) (uint64, error) {
	if action == "HOLD" && notional.Sign() == 0 {
		return 0, nil
	}
	if notional.Sign() <= 0 {
		return 0, ErrResearchResultInvalid
	}
	switch action {
	case "BUY", "ADD":
		if action == "ADD" && job.Request.StrategyProfile != portfolioStrategy && job.NVDAx > 0 {
			return 0, nil
		}
		usdcUSD, rateOK := parseResearchPrice(job.USDCUSD)
		cash, cashOK := parseResearchAmount(job.Request.Portfolio.Cash)
		reserved, reservedOK := parseResearchAmount(job.Request.Portfolio.ReservedCash)
		available, availableOK := solana_balance.UnreservedAmount(job.USDC, job.ReservedUSDC)
		cap, capOK := parseResearchAmount(job.Request.Portfolio.MaxPositionPct)
		if !rateOK || !cashOK || !reservedOK || !availableOK || !capOK || (action == "BUY") != (job.NVDAx == 0) ||
			notional.Cmp(new(big.Rat).Sub(cash, reserved)) > 0 {
			return 0, ErrResearchResultInvalid
		}
		exposure := new(big.Rat)
		if action == "ADD" {
			mark, valid := parseResearchPrice(job.MarkUSD)
			if !valid || len(job.Request.Portfolio.Positions) != 1 {
				return 0, ErrResearchResultInvalid
			}
			exposure.Mul(mark, researchRawUnits(job.NVDAx, 8))
		}
		limit := new(big.Rat).Mul(new(big.Rat).Add(cash, exposure), cap)
		if new(big.Rat).Add(notional, exposure).Cmp(limit) > 0 {
			return 0, ErrResearchResultInvalid
		}
		raw := researchFloorRaw(new(big.Rat).Quo(notional, usdcUSD), 6)
		if raw.Sign() <= 0 || !raw.IsUint64() || raw.Uint64() > available {
			return 0, ErrResearchResultInvalid
		}
		return raw.Uint64(), nil
	case "SELL", "REDUCE":
		if job.NVDAx == 0 || len(job.Request.Portfolio.Positions) != 1 {
			return 0, ErrResearchResultInvalid
		}
		mark, ok := parseResearchAmount(job.Request.Portfolio.Positions[0].MarkUSD)
		if !ok || mark.Sign() <= 0 {
			return 0, ErrResearchResultInvalid
		}
		held := new(big.Rat).Mul(mark, researchRawUnits(job.NVDAx, 8))
		if action == "SELL" && notional.Cmp(held) == 0 {
			return job.NVDAx, nil
		}
		if action == "REDUCE" && notional.Cmp(held) < 0 {
			// Use the original mark for the conversion so projection rounding
			// cannot make a partial reduction larger than the requested value.
			actualMark, valid := parseResearchPrice(job.MarkUSD)
			if !valid {
				return 0, ErrResearchResultInvalid
			}
			raw := researchFloorRaw(new(big.Rat).Quo(notional, actualMark), 8)
			if raw.Sign() > 0 && raw.IsUint64() && raw.Uint64() < job.NVDAx {
				return raw.Uint64(), nil
			}
		}
	}
	return 0, ErrResearchResultInvalid
}
