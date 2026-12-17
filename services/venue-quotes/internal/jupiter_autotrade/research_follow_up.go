package jupiter_autotrade

import (
	"crypto/sha256"
	"errors"
	"math"
	"math/big"
	"time"
)

type FollowUpPlan struct {
	DelaySeconds    int     `json:"delay_seconds"`
	IntervalSeconds int     `json:"interval_seconds"`
	MaxChecks       int     `json:"max_checks"`
	PriceOperator   *string `json:"price_operator"`
	PriceUSD        *string `json:"price_usd"`
	Source          *string `json:"source,omitempty"`
}

const IntradayBreakout = "intraday_breakout"

func (p FollowUpPlan) valid() bool {
	if p.DelaySeconds < 1 || p.DelaySeconds > math.MaxInt32 || p.IntervalSeconds < 1 ||
		p.IntervalSeconds > math.MaxInt32 || p.MaxChecks < 1 || p.MaxChecks > math.MaxInt32 {
		return false
	}
	switch p.TriggerSource() {
	case "timer", "sec_earnings", IntradayBreakout:
		return p.PriceOperator == nil && p.PriceUSD == nil
	case "jupiter_bid", "session_close":
		if p.PriceOperator == nil || p.PriceUSD == nil {
			return false
		}
		price, ok := parseResearchAmount(*p.PriceUSD)
		return (*p.PriceOperator == "at_or_above" || *p.PriceOperator == "at_or_below") && ok && price.Sign() > 0
	default:
		return false
	}
}

func (p FollowUpPlan) TriggerSource() string {
	if p.Source != nil {
		return *p.Source
	}
	if p.PriceUSD != nil {
		return "jupiter_bid"
	}
	return "timer"
}

func (p FollowUpPlan) Matches(price *big.Rat) bool {
	if price == nil || price.Sign() <= 0 || !p.valid() {
		return false
	}
	if p.PriceOperator == nil {
		return true
	}
	threshold, _ := parseResearchAmount(*p.PriceUSD)
	order := price.Cmp(threshold)
	return (*p.PriceOperator == "at_or_above" && order >= 0) || (*p.PriceOperator == "at_or_below" && order <= 0)
}

type FollowUpObservation struct {
	ParentJobID      string                `json:"parent_job_id"`
	ExpiresAt        time.Time             `json:"expires_at"`
	ObservedAt       time.Time             `json:"observed_at"`
	ObservedPriceUSD string                `json:"observed_price_usd"`
	Trigger          FollowUpPlan          `json:"trigger"`
	ParentDecision   *FollowUpParent       `json:"parent_decision,omitempty"`
	ArchiveEvent     *FollowUpArchiveEvent `json:"archive_event,omitempty"`
}

type FollowUpParent struct {
	DecisionID   string    `json:"decision_id"`
	Action       string    `json:"action"`
	AsOf         time.Time `json:"as_of"`
	Thesis       string    `json:"thesis"`
	Invalidation []string  `json:"invalidation_conditions"`
}

type FollowUpArchiveEvent struct {
	Provider   string    `json:"provider"`
	RecordID   string    `json:"record_id"`
	Revision   int       `json:"revision"`
	OccurredAt time.Time `json:"occurred_at"`
	IngestedAt time.Time `json:"ingested_at"`
	PriceUSD   string    `json:"price_usd,omitempty"`
}

func (o FollowUpObservation) validEvidence(asOf time.Time) bool {
	price, ok := parseResearchAmount(o.ObservedPriceUSD)
	if !ok || price.Sign() <= 0 || !o.Trigger.valid() || o.ObservedAt.After(asOf) ||
		o.ObservedAt.Before(asOf.Add(-30*time.Second)) {
		return false
	}
	p := o.ParentDecision
	if p != nil && (!researchUUIDPattern.MatchString(p.DecisionID) || !validFollowUpAction(p.Action) ||
		p.AsOf.IsZero() || p.AsOf.After(asOf) || p.Thesis == "" ||
		len(p.Thesis) > 1024 || len(p.Invalidation) > 4) {
		return false
	}
	if p != nil {
		for _, line := range p.Invalidation {
			if len(line) > 512 {
				return false
			}
		}
	}
	e := o.ArchiveEvent
	switch o.Trigger.TriggerSource() {
	case "session_close", "sec_earnings", IntradayBreakout:
		if e == nil || p == nil || !researchIDPattern.MatchString(e.RecordID) || e.Revision < 1 ||
			!e.OccurredAt.After(p.AsOf) || e.IngestedAt.Before(e.OccurredAt) || e.IngestedAt.After(asOf) {
			return false
		}
		if o.Trigger.TriggerSource() == "session_close" {
			closePrice, ok := parseResearchAmount(e.PriceUSD)
			return e.Provider == "yahoo-finance" && ok && o.Trigger.Matches(closePrice)
		}
		if o.Trigger.TriggerSource() == IntradayBreakout {
			stockPrice, ok := parseResearchAmount(e.PriceUSD)
			return e.Provider == "yahoo-finance" && e.RecordID == "intraday-breakout" && p.Action == "HOLD" &&
				!e.OccurredAt.Before(asOf.Add(-2*time.Minute)) && ok && stockPrice.Sign() > 0
		}
		return e.Provider == "sec-edgar" && e.PriceUSD == ""
	default:
		return e == nil && o.Trigger.Matches(price)
	}
}

func validFollowUpAction(action string) bool {
	switch action {
	case "BUY", "ADD", "HOLD", "REDUCE", "SELL":
		return true
	default:
		return false
	}
}

// Match the Trading API's freshness limit for a submitted observation independently of the queue cadence.
const followUpObservationMaxAge = time.Hour

// ForFollowUp binds an already narrowed job to the original portfolio decision.
// The job ID stays stable even if the request has to be handed off again.
func (job ResearchJob) ForFollowUp(observation FollowUpObservation) (ResearchJob, error) {
	observation.ExpiresAt = earlierResearchTime(observation.ExpiresAt,
		job.Request.Portfolio.AsOf.Add(followUpObservationMaxAge))
	job.Request.FollowUpObservation = &observation
	job.ValidUntil = earlierResearchTime(job.ValidUntil, observation.ExpiresAt)
	job.ID = job.occurrenceID()
	job.Request.ID = job.ID
	job.Request.Portfolio.ID = job.snapshotID()
	job.BindingSHA256 = job.bindingSHA()
	if !job.valid() {
		return ResearchJob{}, errors.New("invalid follow-up research job")
	}
	return job, nil
}

func (job ResearchJob) validFollowUp() bool {
	o := job.Request.FollowUpObservation
	if o == nil {
		return true
	}
	asOf := job.Request.Portfolio.AsOf
	return job.Request.StrategyProfile == portfolioStrategy && len(job.TradableMints) == 1 &&
		(o.Trigger.TriggerSource() != IntradayBreakout || job.NVDAx == 0) &&
		researchUUIDPattern.MatchString(o.ParentJobID) && o.ParentJobID != job.ID && o.validEvidence(asOf) &&
		o.ExpiresAt.After(asOf) && !o.ExpiresAt.After(asOf.Add(followUpObservationMaxAge)) && !job.ValidUntil.After(o.ExpiresAt)
}

func (job ResearchJob) followUpID() string {
	key := "tradingbot/jupiter-follow-up/v1/" + job.Owner + "/" + job.Request.FollowUpObservation.ParentJobID + "/" + job.ExecutionSymbol
	return researchUUID(sha256.Sum256([]byte(key)))
}
