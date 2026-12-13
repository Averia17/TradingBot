package contract

import (
	"encoding/json"
	"errors"
)

type ResearchStrategyProfile string

const (
	SwingThreeDayProfile           ResearchStrategyProfile = "swing_3d_v1"
	SwingThreeDayEarlyEntryProfile ResearchStrategyProfile = "swing_3d_early_entry_v1"
	JupiterPortfolioProfile        ResearchStrategyProfile = "jupiter_portfolio_v1"
)

type AddOnlyCashReserveBPS int

func (bps *AddOnlyCashReserveBPS) UnmarshalJSON(raw []byte) error {
	var value int
	if json.Unmarshal(raw, &value) != nil || value < 1 || value > 9999 {
		return errors.New("add-only cash reserve must be between 1 and 9999 basis points")
	}
	*bps = AddOnlyCashReserveBPS(value)
	return nil
}

func (p *ResearchStrategyProfile) UnmarshalJSON(raw []byte) error {
	var name string
	if json.Unmarshal(raw, &name) != nil {
		return errors.New("unknown research strategy profile")
	}
	switch profile := ResearchStrategyProfile(name); profile {
	case SwingThreeDayProfile, SwingThreeDayEarlyEntryProfile, JupiterPortfolioProfile:
		*p = profile
		return nil
	default:
		return errors.New("unknown research strategy profile")
	}
}

// AllowsEntries constrains new exposure. A later HOLD can extend a live thesis.
func (p ResearchStrategyProfile) AllowsEntries(batch Batch) bool {
	switch p {
	case "":
		return true
	case JupiterPortfolioProfile:
		actions := 0
		for _, intent := range batch.Intents {
			if intent.Action != "HOLD" {
				actions++
			}
			if (intent.Action == "BUY" || intent.Action == "ADD" || intent.Action == "REDUCE") &&
				intent.Horizon.ReviewAfterHours == nil {
				return false
			}
		}
		return actions <= 1
	case SwingThreeDayProfile, SwingThreeDayEarlyEntryProfile:
	default:
		return false
	}
	for _, intent := range batch.Intents {
		if (intent.Action == "BUY" || intent.Action == "ADD") && intent.Horizon.Max > 72 {
			return false
		}
	}
	return true
}
