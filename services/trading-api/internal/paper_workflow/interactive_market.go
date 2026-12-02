package paper_workflow

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"
	"unicode/utf8"

	"tradingbot/trading-api/internal/contract"
)

type interactiveArchiveRecord struct {
	Kind        string          `json:"kind"`
	Provider    string          `json:"provider"`
	ID          string          `json:"record_id"`
	Symbol      string          `json:"symbol"`
	Revision    int             `json:"revision"`
	EventTime   time.Time       `json:"event_time"`
	AvailableAt time.Time       `json:"available_at"`
	IngestedAt  time.Time       `json:"ingested_at"`
	Payload     json.RawMessage `json:"payload"`
}

// verifyInteractiveMarket checks the exact pinned bytes for fresh, locally
// known market prices. The worker applies the full prepared archive contract.
func verifyInteractiveMarket(root *os.Root, reference ArchiveReference, entries []*registryEntry, cutoff time.Time, maxAge time.Duration) (time.Time, error) {
	const maxArchiveBytes = 16 << 20 // Same archive limit as the prepared worker.
	raw, err := readInteractiveResearchFile(root, reference.Ref, maxArchiveBytes)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != reference.SHA256 || !utf8.Valid(raw) {
		return time.Time{}, errors.New("cannot verify interactive market archive SHA-256")
	}
	var archive struct {
		Version string                     `json:"schema_version"`
		Source  string                     `json:"source_mode"`
		Records []interactiveArchiveRecord `json:"records"`
	}
	if contract.Decode(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), nil, &archive) != nil ||
		(archive.Version != "0.1" && archive.Version != "0.2") || archive.Source != "local_archive" {
		return time.Time{}, errors.New("interactive research requires a local market archive")
	}
	bySymbol := make(map[string]*registryEntry, len(entries))
	for _, entry := range entries {
		bySymbol[entry.Symbol] = entry
	}
	latest := make(map[[3]string]interactiveArchiveRecord)
	for _, bar := range archive.Records {
		entry := bySymbol[bar.Symbol]
		if bar.Kind != "bar" || entry == nil || !slices.Contains(entry.RecordProviders, bar.Provider) || bar.IngestedAt.After(cutoff) {
			continue
		}
		if bar.ID == "" || bar.Revision < 1 || bar.EventTime.IsZero() || bar.AvailableAt.Before(bar.EventTime) || bar.IngestedAt.Before(bar.AvailableAt) {
			return time.Time{}, errors.New("invalid interactive market bar identity or times")
		}
		key := [3]string{bar.Symbol, bar.Provider, bar.ID}
		prior, exists := latest[key]
		if exists && prior.Revision == bar.Revision {
			return time.Time{}, errors.New("duplicate interactive market bar revision")
		}
		if !exists || prior.Revision < bar.Revision {
			latest[key] = bar
		}
	}
	observed := make(map[string]time.Time, len(entries))
	for _, bar := range latest {
		entry := bySymbol[bar.Symbol]
		if !bar.EventTime.Before(entry.EffectiveAt) && bar.EventTime.After(observed[bar.Symbol]) &&
			interactiveBarMatches(bar.Payload, entry.SecurityID) {
			observed[bar.Symbol] = bar.EventTime
		}
	}
	oldest := cutoff
	for _, entry := range entries {
		at := observed[entry.Symbol]
		if at.IsZero() || cutoff.Sub(at) > maxAge {
			return time.Time{}, fmt.Errorf("fresh archived market price is unavailable for %s", entry.Symbol)
		}
		if at.Before(oldest) {
			oldest = at
		}
	}
	return oldest.UTC(), nil
}

func interactiveBarMatches(payload json.RawMessage, securityID string) bool {
	var price struct {
		SecurityID string `json:"security_id"`
		Close      string `json:"close"`
		Price      string `json:"price_usd"`
	}
	if json.Unmarshal(payload, &price) != nil || price.SecurityID != securityID {
		return false
	}
	if price.Close == "" {
		price.Close = price.Price
	}
	amount, err := contract.Amount(price.Close)
	return err == nil && amount.Sign() > 0
}
