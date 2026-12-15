package jupiter_autotrade

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"
	"unicode/utf8"
)

var errResearchArchive = errors.New("owner-pinned archive or xStock identity is missing, invalid or stale")

type researchRegistryEntry struct {
	ResearchSecurityBinding
	UniverseProvider string     `json:"-"`
	AvailableAt      time.Time  `json:"available_at"`
	EffectiveAt      time.Time  `json:"effective_at"`
	ExpiresAt        *time.Time `json:"expires_at"`
	Providers        []string   `json:"record_providers"`
	SECCIK           *string    `json:"sec_cik"`
	Instrument       *struct {
		ID       string `json:"instrument_id"`
		Version  string `json:"registry_version"`
		Decimals *int   `json:"decimals"`
	} `json:"instrument"`
}

type researchArchiveBar struct {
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

func readResearchArchive(root *os.Root, ref ResearchReference) ([]researchArchiveBar, error) {
	raw, err := readResearchPinnedFile(root, ref, 16<<20)
	if err != nil {
		return nil, err
	}
	var archive struct {
		Version string               `json:"schema_version"`
		Source  string               `json:"source_mode"`
		Records []researchArchiveBar `json:"records"`
	}
	if decodeResearchJSON(raw, &archive) != nil ||
		(archive.Version != "0.1" && archive.Version != "0.2") || archive.Source != "local_archive" {
		return nil, errResearchArchive
	}
	return archive.Records, nil
}

func researchArchiveValidity(config ResearchConfig, cutoff time.Time) (time.Time, error) {
	root, err := os.OpenRoot(config.ArchiveRoot)
	if err != nil {
		return time.Time{}, errResearchArchive
	}
	defer root.Close()
	entries, err := readResearchRegistryEntries(root, config, cutoff)
	if err != nil {
		return time.Time{}, err
	}
	records, err := readResearchArchive(root, config.DataManifest)
	if err != nil {
		return time.Time{}, err
	}
	bySymbol := make(map[string][]researchArchiveBar, len(entries))
	for _, row := range records {
		if row.Kind == "bar" {
			bySymbol[row.Symbol] = append(bySymbol[row.Symbol], row)
		}
	}
	var until time.Time
	for _, entry := range entries {
		deadline, err := researchMarketValidity(entry, bySymbol[entry.Symbol], cutoff, config.MaxArchiveAge)
		if err != nil {
			return time.Time{}, fmt.Errorf("%w: %s", err, entry.Symbol)
		}
		if until.IsZero() || deadline.Before(until) {
			until = deadline
		}
	}
	return until, nil
}

func researchMarketValidity(entry researchRegistryEntry, records []researchArchiveBar,
	cutoff time.Time, maxAge time.Duration) (time.Time, error) {
	latest := map[[2]string]researchArchiveBar{}
	revisions := map[struct {
		Provider string
		ID       string
		Revision int
	}]bool{}
	for _, row := range records {
		if !slices.Contains(entry.Providers, row.Provider) || row.IngestedAt.After(cutoff) {
			continue
		}
		if !researchIDPattern.MatchString(row.ID) || row.Revision < 1 || row.EventTime.IsZero() ||
			row.AvailableAt.Before(row.EventTime) || row.IngestedAt.Before(row.AvailableAt) {
			return time.Time{}, errResearchArchive
		}
		revision := struct {
			Provider string
			ID       string
			Revision int
		}{row.Provider, row.ID, row.Revision}
		if revisions[revision] {
			return time.Time{}, errResearchArchive
		}
		revisions[revision] = true
		key := [2]string{row.Provider, row.ID}
		if prior, ok := latest[key]; !ok || row.Revision > prior.Revision {
			latest[key] = row
		}
	}
	var observed time.Time
	for _, row := range latest {
		if row.EventTime.Before(entry.EffectiveAt) || !row.EventTime.After(observed) {
			continue
		}
		var payload struct {
			SecurityID string `json:"security_id"`
			Close      string `json:"close"`
			PriceUSD   string `json:"price_usd"`
		}
		if json.Unmarshal(row.Payload, &payload) != nil || payload.SecurityID != entry.SecurityID {
			continue
		}
		price := payload.Close
		if price == "" {
			price = payload.PriceUSD
		}
		if _, ok := parseResearchPrice(price); ok {
			observed = row.EventTime
		}
	}
	until := observed.Add(maxAge)
	if observed.IsZero() || !cutoff.Before(until) {
		return time.Time{}, errResearchArchive
	}
	if entry.ExpiresAt != nil {
		until = earlierResearchTime(until, *entry.ExpiresAt)
	}
	return until, nil
}

func readResearchRegistry(root *os.Root, config ResearchConfig, cutoff time.Time) (researchRegistryEntry, error) {
	config.Scope = nil
	config.TradableMints = nil
	entries, err := readResearchRegistryEntries(root, config, cutoff)
	if err != nil {
		return researchRegistryEntry{}, err
	}
	return entries[0], nil
}

func readResearchRegistryEntries(root *os.Root, config ResearchConfig, cutoff time.Time) ([]researchRegistryEntry, error) {
	bindings, ok := config.bindings()
	if !ok {
		return nil, errResearchArchive
	}
	raw, err := readResearchPinnedFile(root, config.IdentityRegistry, 1<<20)
	if err != nil {
		return nil, err
	}
	var registry struct {
		Version          string                  `json:"schema_version"`
		UniverseProvider string                  `json:"universe_provider"`
		Entries          []researchRegistryEntry `json:"entries"`
	}
	if decodeResearchJSON(raw, &registry) != nil || registry.Version != "0.1" ||
		!researchIDPattern.MatchString(registry.UniverseProvider) || len(registry.Entries) == 0 || len(registry.Entries) > 1000 {
		return nil, errResearchArchive
	}
	matches := make(map[string]researchRegistryEntry, len(bindings))
	expectedSymbols := make(map[string]string, len(bindings))
	expectedIdentities := make(map[string]string, len(bindings))
	expectedInstruments := map[string]string{config.symbol(): config.InstrumentID}
	if len(config.TradableMints) != 0 && len(config.TradableMints) != len(bindings) {
		return nil, errResearchArchive
	}
	for i, binding := range bindings {
		expectedSymbols[binding.Symbol] = binding.SecurityID
		expectedIdentities[binding.SecurityID] = binding.Symbol
		if len(config.TradableMints) != 0 && config.TradableMints[i] != "" {
			expectedInstruments[binding.Symbol] = "solana:" + config.TradableMints[i]
		}
	}
	for _, entry := range registry.Entries {
		if entry.AvailableAt.After(cutoff) || entry.EffectiveAt.After(cutoff) {
			continue
		}
		if entry.Instrument != nil && entry.Instrument.ID == config.InstrumentID && entry.SecurityID != config.SecurityID {
			return nil, errResearchArchive
		}
		if (expectedSymbols[entry.Symbol] == "" && expectedIdentities[entry.SecurityID] == "") ||
			(entry.ExpiresAt != nil && !cutoff.Before(*entry.ExpiresAt)) {
			continue
		}
		if matches[entry.Symbol].Symbol != "" || expectedSymbols[entry.Symbol] != entry.SecurityID ||
			expectedIdentities[entry.SecurityID] != entry.Symbol ||
			entry.AvailableAt.IsZero() || entry.EffectiveAt.IsZero() || len(entry.Providers) == 0 {
			return nil, errResearchArchive
		}
		if instrument := expectedInstruments[entry.Symbol]; instrument != "" && (entry.Instrument == nil || entry.Instrument.ID != instrument ||
			entry.Instrument.Decimals == nil || *entry.Instrument.Decimals != 8 || !researchIDPattern.MatchString(entry.Instrument.Version)) {
			return nil, errResearchArchive
		}
		entry.UniverseProvider = registry.UniverseProvider
		matches[entry.Symbol] = entry
	}
	entries := make([]researchRegistryEntry, 0, len(bindings))
	for _, binding := range bindings {
		entry, ok := matches[binding.Symbol]
		if !ok {
			return nil, fmt.Errorf("%w: %s", errResearchArchive, binding.Symbol)
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func readResearchPinnedFile(root *os.Root, ref ResearchReference, limit int64) ([]byte, error) {
	info, err := root.Stat(ref.Ref)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errResearchArchive
	}
	file, err := root.Open(ref.Ref)
	if err != nil {
		return nil, errResearchArchive
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) > limit || !utf8.Valid(raw) || fmt.Sprintf("%x", sha256.Sum256(raw)) != ref.SHA256 {
		return nil, errResearchArchive
	}
	return bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), nil
}
