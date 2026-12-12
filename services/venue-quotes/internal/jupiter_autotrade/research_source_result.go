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
}

type researchProvenance struct {
	JobID                   string                    `json:"job_id"`
	Attempt                 int                       `json:"attempt"`
	PolicyVersion           string                    `json:"policy_version"`
	DataManifest            ResearchReference         `json:"data_manifest"`
	IdentityRegistry        ResearchReference         `json:"identity_registry"`
	Bindings                []researchSecurityBinding `json:"security_bindings"`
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
		Min int `json:"min_hours"`
		Max int `json:"max_hours"`
	} `json:"horizon"`
	Thesis       []string `json:"thesis"`
	Invalidation []string `json:"invalidation_conditions"`
	Evidence     []string `json:"evidence_ids"`
	CostBPS      *int     `json:"max_execution_cost_bps"`
	ID           string   `json:"decision_id"`
}

func checkResearchResult(job ResearchJob, created time.Time, receipt researchResultReceipt, now time.Time, maxAge time.Duration) (ResearchPoll, error) {
	if len(job.Request.RequestedSymbols) != 1 {
		return ResearchPoll{}, ErrResearchResultInvalid
	}
	symbol := job.Request.RequestedSymbols[0]
	batch := receipt.Result.Batch
	expires := earlierResearchTime(batch.ExpiresAt, earlierResearchTime(job.ValidUntil, batch.AsOf.Add(maxAge))).UTC()
	if receipt.ID != job.ID || receipt.Status != "completed" || receipt.Attempt < 1 || receipt.Attempt > 3 ||
		receipt.CompletedAt.Before(created) || receipt.CompletedAt.After(now) ||
		receipt.Result.Version != "0.4" || !preparedResearchProvenance(job, receipt.Attempt, receipt.Result.Metadata) ||
		batch.Version != "0.1" || batch.Mode != "research" || !researchUUIDPattern.MatchString(batch.RunID) ||
		batch.SnapshotID != job.Request.Portfolio.ID || !batch.AsOf.Equal(job.Request.Portfolio.AsOf) ||
		batch.CreatedAt.Before(created) || batch.CreatedAt.After(receipt.CompletedAt) || !now.Before(expires) ||
		len(batch.Intents) != 1 || !validResearchReports(symbol, batch.Evidence, receipt.Result.Reports) {
		return ResearchPoll{}, ErrResearchResultInvalid
	}
	intent := batch.Intents[0]
	notional, valid := parseResearchAmount(intent.NotionalUSD)
	if !valid || !checkedResearchIntent(symbol, intent, batch.Evidence) {
		return ResearchPoll{}, ErrResearchResultInvalid
	}
	raw, err := researchInputAmount(job, intent.Action, notional)
	if err != nil {
		return ResearchPoll{}, err
	}
	result := ResearchPoll{Status: "completed", Action: intent.Action}
	if raw > 0 || intent.Action == "HOLD" {
		var amount string
		if raw > 0 {
			amount = strconv.FormatUint(raw, 10)
		}
		result.Signal = &Signal{ID: intent.ID, Owner: job.Owner, SnapshotSHA256: job.SnapshotSHA256,
			Side: intent.Action, RawAmount: amount, ExpiresAt: expires, MaxExecutionCostBPS: uint16(*intent.CostBPS)}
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

func validResearchReports(symbol string, evidence map[string]string, reports map[string]map[string]string) bool {
	bySymbol := reports[symbol]
	if len(reports) != 1 || len(bySymbol) != 3 || len(evidence) != 3 {
		return false
	}
	for _, field := range []string{"market_report", "news_report", "fundamentals_report"} {
		text := bySymbol[field]
		if strings.TrimSpace(text) == "" || evidence[symbol+":"+field] != fmt.Sprintf("%x", sha256.Sum256([]byte(text))) {
			return false
		}
	}
	return true
}

func checkedResearchIntent(symbol string, intent researchIntent, evidence map[string]string) bool {
	if intent.Symbol != symbol || !researchUUIDPattern.MatchString(intent.ID) ||
		intent.Horizon.Min < 1 || intent.Horizon.Max < intent.Horizon.Min ||
		len(intent.Thesis) == 0 || len(intent.Invalidation) == 0 ||
		intent.CostBPS == nil || *intent.CostBPS < 0 || *intent.CostBPS > 1000 {
		return false
	}
	if (intent.Action == "BUY" || intent.Action == "ADD") && intent.Horizon.Max > 72 {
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
	case "BUY":
		usdcUSD, rateOK := parseResearchPrice(job.USDCUSD)
		cash, cashOK := parseResearchAmount(job.Request.Portfolio.Cash)
		cap, capOK := parseResearchAmount(job.Request.Portfolio.MaxPositionPct)
		if job.NVDAx != 0 || !rateOK || !cashOK || !capOK || notional.Cmp(new(big.Rat).Mul(cash, cap)) > 0 {
			return 0, ErrResearchResultInvalid
		}
		raw := researchFloorRaw(new(big.Rat).Quo(notional, usdcUSD), 6)
		if raw.Sign() <= 0 || !raw.IsUint64() || raw.Uint64() > job.USDC-job.ReservedUSDC {
			return 0, ErrResearchResultInvalid
		}
		return raw.Uint64(), nil
	case "SELL", "REDUCE", "ADD":
		if job.NVDAx == 0 || len(job.Request.Portfolio.Positions) != 1 {
			return 0, ErrResearchResultInvalid
		}
		if action == "ADD" {
			return 0, nil // A separate total-exposure cap is needed to enable ADD.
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
