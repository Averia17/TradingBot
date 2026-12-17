package contract

import (
	"math"
	"math/big"
	"regexp"
	"slices"
	"time"
)

type FollowUpPlan struct {
	DelaySeconds    int     `json:"delay_seconds"`
	IntervalSeconds int     `json:"interval_seconds"`
	MaxChecks       int     `json:"max_checks"`
	Operator        *string `json:"price_operator"`
	PriceUSD        *string `json:"price_usd"`
	Source          *string `json:"source,omitempty"`
}

func (p FollowUpPlan) Valid() bool {
	if p.DelaySeconds < 1 || p.DelaySeconds > math.MaxInt32 || p.IntervalSeconds < 1 ||
		p.IntervalSeconds > math.MaxInt32 || p.MaxChecks < 1 || p.MaxChecks > math.MaxInt32 {
		return false
	}
	switch p.triggerSource() {
	case "timer", "sec_earnings", "intraday_breakout":
		return p.Operator == nil && p.PriceUSD == nil
	case "jupiter_bid", "session_close":
		return p.Operator != nil && p.PriceUSD != nil &&
			(*p.Operator == "at_or_above" || *p.Operator == "at_or_below") && positiveFollowUpPrice(*p.PriceUSD) != nil
	default:
		return false
	}
}

func (p FollowUpPlan) triggerSource() string {
	if p.Source != nil {
		return *p.Source
	}
	if p.PriceUSD != nil {
		return "jupiter_bid"
	}
	return "timer"
}

func (p FollowUpPlan) IsIntradayBreakout() bool {
	return p.triggerSource() == "intraday_breakout"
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

var followUpRecordID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func (o FollowUpObservation) Valid(asOf time.Time) bool {
	price := positiveFollowUpPrice(o.ObservedPriceUSD)
	if price == nil || !o.Trigger.Valid() || o.ObservedAt.After(asOf) ||
		o.ObservedAt.Before(asOf.Add(-30*time.Second)) || !o.ExpiresAt.After(asOf) ||
		o.ExpiresAt.After(asOf.Add(time.Hour)) {
		return false
	}
	p := o.ParentDecision
	if p != nil {
		if !slices.Contains([]string{"BUY", "ADD", "HOLD", "REDUCE", "SELL"}, p.Action) ||
			p.AsOf.IsZero() || p.AsOf.After(asOf) || p.Thesis == "" ||
			len(p.Thesis) > 1024 || len(p.Invalidation) > 4 {
			return false
		}
		for _, line := range p.Invalidation {
			if len(line) > 512 {
				return false
			}
		}
	}
	e := o.ArchiveEvent
	switch o.Trigger.triggerSource() {
	case "session_close", "sec_earnings", "intraday_breakout":
		if e == nil || p == nil || !followUpRecordID.MatchString(e.RecordID) || e.Revision < 1 ||
			!e.OccurredAt.After(p.AsOf) || e.IngestedAt.Before(e.OccurredAt) || e.IngestedAt.After(asOf) {
			return false
		}
		if o.Trigger.triggerSource() == "sec_earnings" {
			return e.Provider == "sec-edgar" && e.PriceUSD == ""
		}
		price = positiveFollowUpPrice(e.PriceUSD)
		if e.Provider != "yahoo-finance" || price == nil {
			return false
		}
		if o.Trigger.triggerSource() == "intraday_breakout" {
			return p.Action == "HOLD" && e.RecordID == "intraday-breakout" && !e.OccurredAt.Before(asOf.Add(-2*time.Minute))
		}
	default:
		if e != nil {
			return false
		}
	}
	if o.Trigger.Operator == nil {
		return true
	}
	order := price.Cmp(positiveFollowUpPrice(*o.Trigger.PriceUSD))
	return (*o.Trigger.Operator == "at_or_above" && order >= 0) || (*o.Trigger.Operator == "at_or_below" && order <= 0)
}

func (o FollowUpObservation) RequiresFlatPortfolio() bool {
	return o.Trigger.triggerSource() == "intraday_breakout"
}

func positiveFollowUpPrice(raw string) *big.Rat {
	if !decimalPattern.MatchString(raw) {
		return nil
	}
	price, ok := new(big.Rat).SetString(raw)
	if !ok || price.Sign() <= 0 {
		return nil
	}
	return price
}
