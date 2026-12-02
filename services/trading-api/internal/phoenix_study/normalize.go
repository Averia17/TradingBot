// Package phoenix_study normalizes observed Phoenix market data for equity-route research.
package phoenix_study

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/equity_route"
	"tradingbot/trading-api/internal/phoenix_market"
)

const (
	accountSource = "owner_supplied_phoenix_account"
	MaxPlanBytes  = 64 << 10
)

var sha256Hex = regexp.MustCompile(`^[a-f0-9]{64}$`)

type plan struct {
	Version              string          `json:"schema_version"`
	Symbol               string          `json:"symbol"`
	SecurityID           string          `json:"security_id"`
	Horizon              int             `json:"horizon_hours"`
	Quantity             uint64          `json:"quantity"`
	ClearCorporateWindow *bool           `json:"corporate_action_window_clear"`
	MarketStressUp       *int            `json:"market_stress_up_bps"`
	MarketStressDown     *int            `json:"market_stress_down_bps"`
	ExecutionStress      *int            `json:"execution_stress_bps"`
	BasisStress          *int            `json:"basis_stress_bps"`
	FundingStress        *int            `json:"funding_stress_bps"`
	MaxInputAge          int             `json:"max_input_age_seconds"`
	Account              accountPlan     `json:"account"`
	Policy               json.RawMessage `json:"policy"`
}

type accountPlan struct {
	Source                string    `json:"source"`
	SnapshotID            string    `json:"snapshot_id"`
	SHA256                string    `json:"snapshot_sha256"`
	ObservedAt            time.Time `json:"observed_at"`
	AvailableAt           time.Time `json:"available_at"`
	PerpCollateralUSD     string    `json:"perp_collateral_usd"`
	RemainingStressBudget string    `json:"remaining_stress_budget_usd"`
	HasOpenPerps          *bool     `json:"has_open_perps"`
	HasPendingOrders      *bool     `json:"has_pending_orders"`
}

// MarketSymbol validates the owner plan before a public market request.
func MarketSymbol(raw []byte) (string, error) {
	p, err := parsePlan(raw)
	if err != nil {
		return "", err
	}
	return p.Symbol, nil
}

// Normalize turns one fetched public market snapshot and an owner-supplied
// account observation into a study with no order or execution authority.
func Normalize(rawPlan []byte, market phoenix_market.Snapshot, now time.Time) ([]byte, error) {
	p, err := parsePlan(rawPlan)
	if err != nil {
		return nil, err
	}
	now = now.UTC()
	maxAge := time.Duration(p.MaxInputAge) * time.Second
	if !fresh(p.Account.ObservedAt, p.Account.AvailableAt, now, maxAge) {
		return nil, errors.New("owner-supplied Phoenix account snapshot is stale or unavailable")
	}
	if market.Symbol != p.Symbol || market.MarketPubkey == "" || !sha256Hex.MatchString(market.SHA256) ||
		!fresh(market.ObservedAt, market.AvailableAt, now, maxAge) {
		return nil, errors.New("Phoenix market snapshot is stale, unavailable, or mismatched")
	}
	if market.ExternalSessionUntil.Before(now.Add(time.Duration(p.Horizon) * time.Hour)) {
		return nil, errors.New("Phoenix external trading session does not cover the research horizon")
	}
	scenario, err := estimate(p, market)
	if err != nil {
		return nil, err
	}
	inputDigest, err := normalizeDigest(rawPlan, market)
	if err != nil {
		return nil, err
	}
	raw, err := json.MarshalIndent(map[string]any{
		"schema_version": "0.1", "source_mode": "observed_market",
		"normalization_input_sha256": inputDigest, "as_of": now, "horizon_hours": p.Horizon,
		"phoenix_inputs": map[string]any{
			"market_observation_sha256": market.SHA256,
			"account_source":            p.Account.Source,
			"account_snapshot_sha256":   p.Account.SHA256,
			"account_observed_at":       p.Account.ObservedAt.UTC(),
		},
		"account": map[string]any{
			"snapshot_id": p.Account.SnapshotID, "spot_cash_usd": "0",
			"perp_collateral_usd":         p.Account.PerpCollateralUSD,
			"remaining_stress_budget_usd": p.Account.RemainingStressBudget,
			"has_open_perps":              *p.Account.HasOpenPerps,
			"has_pending_orders":          *p.Account.HasPendingOrders,
		},
		"policy": p.Policy,
		"securities": []any{map[string]any{
			"symbol": p.Symbol, "security_id": p.SecurityID, "held_spot": nil,
			"corporate_action_window_clear": *p.ClearCorporateWindow,
			"market_stress_up_bps":          *p.MarketStressUp,
			"market_stress_down_bps":        *p.MarketStressDown,
			"sizes": []any{map[string]any{
				"notional_usd": scenario.Notional, "spot": nil, "perp": scenario.Quote,
			}},
		}},
	}, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode observed Phoenix route study: %w", err)
	}
	raw = append(raw, '\n')
	if _, err := equity_route.LoadStudy(raw); err != nil {
		return nil, fmt.Errorf("validate observed Phoenix route study: %w", err)
	}
	return raw, nil
}

func parsePlan(raw []byte) (plan, error) {
	var p plan
	if len(raw) > MaxPlanBytes || contract.Decode(raw, nil, &p) != nil ||
		p.Version != "0.1" || contract.CheckSymbols([]string{p.Symbol}) != nil ||
		p.SecurityID == "" || p.Horizon < 1 || p.Horizon > 720 ||
		p.Quantity < 1 || p.Quantity > 1_000_000 ||
		p.ClearCorporateWindow == nil || p.MaxInputAge < 1 || p.MaxInputAge > 300 ||
		len(p.Policy) == 0 || p.Policy[0] != '{' {
		return plan{}, errors.New("invalid Phoenix research plan")
	}
	if p.MarketStressUp == nil || *p.MarketStressUp < 0 || *p.MarketStressUp > 30_000 {
		return plan{}, errors.New("Phoenix research plan requires an explicit upward stress assumption")
	}
	for _, stress := range []*int{p.MarketStressDown, p.ExecutionStress, p.BasisStress, p.FundingStress} {
		if stress == nil || *stress < 0 || *stress > 10_000 {
			return plan{}, errors.New("Phoenix research plan requires explicit stress assumptions in basis points")
		}
	}
	if _, err := contract.Amount(p.Account.PerpCollateralUSD); err != nil {
		return plan{}, errors.New("invalid Phoenix account collateral")
	}
	if _, err := contract.Amount(p.Account.RemainingStressBudget); err != nil {
		return plan{}, errors.New("invalid Phoenix account stress budget")
	}
	if p.Account.Source != accountSource || p.Account.SnapshotID == "" || !sha256Hex.MatchString(p.Account.SHA256) ||
		p.Account.HasOpenPerps == nil || p.Account.HasPendingOrders == nil {
		return plan{}, errors.New("Phoenix research requires a stamped owner-supplied account snapshot")
	}
	return p, nil
}

func fresh(observed, available, now time.Time, maxAge time.Duration) bool {
	return !now.IsZero() && !observed.IsZero() && !available.Before(observed) &&
		!available.After(now) && now.Sub(observed) <= maxAge
}

func normalizeDigest(rawPlan []byte, market phoenix_market.Snapshot) (string, error) {
	rawMarket, err := json.Marshal(market)
	if err != nil {
		return "", fmt.Errorf("hash Phoenix market snapshot: %w", err)
	}
	hash := sha256.New()
	hash.Write([]byte("tradingbot:phoenix-study:v1\x00"))
	hash.Write(rawPlan)
	hash.Write([]byte{0})
	hash.Write(rawMarket)
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}
