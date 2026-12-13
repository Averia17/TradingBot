package jupiter_autotrade

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"time"
)

// ShadowEventSource resolves the market publication visible to the observer.
type ShadowEventSource func() (string, ResearchReference, error)

type shadowReviewEvent struct {
	Mint       string            `json:"mint"`
	Checkpoint time.Time         `json:"checkpoint_at"`
	Manifest   ResearchReference `json:"data_manifest"`
	Event      shadowFact        `json:"event"`
	Form       string            `json:"form"`
}

func observeShadowEvents(source ShadowEventSource, comparison *shadowComparison, sample *shadowCheckpointSample, due time.Time) {
	if source == nil || sample.Status != "sampled" {
		return
	}
	sample.EventStatus = "unavailable"
	path, pin, err := source()
	if err != nil {
		return
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return
	}
	defer root.Close()
	rows, err := readResearchArchive(root, pin)
	if err != nil {
		return
	}
	sample.EventStatus = "checked"
	seen := make(map[string]bool)
	for _, entry := range comparison.entries() {
		if entry == nil || entry.Buy == nil || entry.Asset == nil || seen[entry.Asset.Mint] {
			continue
		}
		asset := *entry.Asset
		seen[asset.Mint] = true
		identity, err := readResearchRegistry(root, ResearchConfig{
			IdentityRegistry: asset.IdentityRegistry, InstrumentID: "solana:" + asset.Mint, SecurityID: asset.SecurityID,
		}, due)
		if err != nil || identity.SECCIK == nil {
			sample.EventStatus = "partial"
			continue
		}
		var first *shadowReviewEvent
		for _, row := range rows {
			if row.Symbol != asset.Symbol || row.Provider != "sec-edgar" || row.Kind != "filing" ||
				!row.EventTime.After(entry.Buy.ObservedAt) || row.IngestedAt.After(due) ||
				row.AvailableAt.Before(row.EventTime) || row.IngestedAt.Before(row.AvailableAt) ||
				!researchIDPattern.MatchString(row.ID) || row.Revision < 1 {
				continue
			}
			var payload shadowPayload
			if json.Unmarshal(row.Payload, &payload) != nil || payload.SecurityID != asset.SecurityID || payload.CIK != *identity.SECCIK {
				continue
			}
			form := strings.SplitN(payload.Form, "/", 2)[0]
			if !slices.Contains([]string{"8-K", "6-K", "10-Q", "10-K"}, form) {
				continue
			}
			if first == nil || row.IngestedAt.Before(first.Event.IngestedAt) ||
				row.IngestedAt.Equal(first.Event.IngestedAt) && row.ID < first.Event.ID {
				first = &shadowReviewEvent{asset.Mint, due, pin, *asShadowFact(row), form}
			}
		}
		if first != nil {
			sample.Events = append(sample.Events, *first)
		}
	}
}
