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
	observed, err := interactiveMarketTimes(root, reference, entries, cutoff)
	if err != nil {
		return time.Time{}, err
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

func interactiveMarketTimes(root *os.Root, reference ArchiveReference, entries []*registryEntry, cutoff time.Time) (map[string]time.Time, error) {
	records, err := readInteractiveMarketArchive(root, reference)
	if err != nil {
		return nil, err
	}
	bySymbol := make(map[string]*registryEntry, len(entries))
	for _, entry := range entries {
		bySymbol[entry.Symbol] = entry
	}
	latest, err := latestInteractiveRecords(records, cutoff, func(record interactiveArchiveRecord) bool {
		entry := bySymbol[record.Symbol]
		return record.Kind == "bar" && entry != nil && slices.Contains(entry.RecordProviders, record.Provider)
	})
	if err != nil {
		return nil, err
	}
	observed := make(map[string]time.Time, len(entries))
	for _, bar := range latest {
		entry := bySymbol[bar.Symbol]
		if !bar.EventTime.Before(entry.EffectiveAt) && bar.EventTime.After(observed[bar.Symbol]) &&
			interactiveBarMatches(bar.Payload, entry.SecurityID) {
			observed[bar.Symbol] = bar.EventTime
		}
	}
	return observed, nil
}

func readInteractiveMarketArchive(root *os.Root, reference ArchiveReference) ([]interactiveArchiveRecord, error) {
	const maxArchiveBytes = 16 << 20 // Same archive limit as the prepared worker.
	raw, err := readInteractiveResearchFile(root, reference.Ref, maxArchiveBytes)
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(raw)) != reference.SHA256 || !utf8.Valid(raw) {
		return nil, errors.New("cannot verify interactive market archive SHA-256")
	}
	var archive struct {
		Version string                     `json:"schema_version"`
		Source  string                     `json:"source_mode"`
		Records []interactiveArchiveRecord `json:"records"`
	}
	if contract.Decode(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), nil, &archive) != nil ||
		(archive.Version != "0.1" && archive.Version != "0.2") || archive.Source != "local_archive" {
		return nil, errors.New("interactive research requires a local market archive")
	}
	return archive.Records, nil
}

func latestInteractiveRecords(records []interactiveArchiveRecord, cutoff time.Time,
	include func(interactiveArchiveRecord) bool) (map[[4]string]interactiveArchiveRecord, error) {
	latest := make(map[[4]string]interactiveArchiveRecord)
	for _, record := range records {
		if record.IngestedAt.After(cutoff) || !include(record) {
			continue
		}
		if record.ID == "" || record.Revision < 1 || record.EventTime.IsZero() ||
			record.AvailableAt.Before(record.EventTime) || record.IngestedAt.Before(record.AvailableAt) {
			return nil, errors.New("invalid interactive archive record identity or times")
		}
		key := [4]string{record.Kind, record.Symbol, record.Provider, record.ID}
		prior, exists := latest[key]
		if exists && prior.Revision == record.Revision {
			return nil, errors.New("duplicate interactive archive record revision")
		}
		if !exists || prior.Revision < record.Revision {
			latest[key] = record
		}
	}
	return latest, nil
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
