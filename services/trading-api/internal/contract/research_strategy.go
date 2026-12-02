package contract

import (
	"encoding/json"
	"errors"
)

type ResearchStrategyProfile string

const SwingThreeDayProfile ResearchStrategyProfile = "swing_3d_v1"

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
	if json.Unmarshal(raw, &name) != nil || ResearchStrategyProfile(name) != SwingThreeDayProfile {
		return errors.New("unknown research strategy profile")
	}
	*p = ResearchStrategyProfile(name)
	return nil
}

// AllowsEntries constrains new exposure. A later HOLD can extend a live thesis.
func (p ResearchStrategyProfile) AllowsEntries(batch Batch) bool {
	if p != SwingThreeDayProfile {
		return p == ""
	}
	for _, intent := range batch.Intents {
		if (intent.Action == "BUY" || intent.Action == "ADD") && intent.Horizon.Max > 72 {
			return false
		}
	}
	return true
}
