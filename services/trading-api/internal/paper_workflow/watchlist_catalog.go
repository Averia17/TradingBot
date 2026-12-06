package paper_workflow

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"tradingbot/trading-api/internal/jobs"
)

// WatchlistCatalog checks for the inputs required by the prepared worker.
// The worker still validates the complete archive and projects exact evidence.
func (p *InteractiveResearch) WatchlistCatalog(now time.Time, symbol string, exact bool) ([]jobs.WatchSecurity, error) {
	root, err := os.OpenRoot(p.archiveRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	registry, err := readIdentityRegistry(root, p.registry)
	if err != nil {
		return nil, err
	}
	symbols := make(map[string]int)
	ids := make(map[string]int)
	var candidates []*registryEntry
	for i := range registry.Entries {
		entry := &registry.Entries[i]
		if !entry.activeAt(now) {
			continue
		}
		symbols[entry.Symbol]++
		ids[entry.SecurityID]++
		if entry.Symbol == symbol || (!exact && strings.HasPrefix(entry.Symbol, symbol)) {
			candidates = append(candidates, entry)
		}
	}
	candidates = slices.DeleteFunc(candidates, func(entry *registryEntry) bool {
		return symbols[entry.Symbol] != 1 || ids[entry.SecurityID] != 1
	})
	bindings := make([]jobs.WatchSecurity, 0)
	if len(candidates) == 0 {
		return bindings, nil
	}
	input, err := p.marketInput(root)
	if err != nil {
		return nil, err
	}
	records, err := readInteractiveMarketArchive(root, input.DataManifest)
	if err != nil {
		return nil, err
	}
	bySymbol := make(map[string]*registryEntry, len(candidates))
	for _, entry := range candidates {
		bySymbol[entry.Symbol] = entry
	}
	latest, err := latestInteractiveRecords(records, now, func(record interactiveArchiveRecord) bool {
		if record.Kind == "listing" {
			return record.Provider == registry.UniverseProvider
		}
		entry := bySymbol[record.Symbol]
		return entry != nil && (record.Kind == "bar" || record.Kind == "news" || record.Kind == "filing") &&
			(slices.Contains(entry.RecordProviders, record.Provider) || (record.Kind == "filing" && record.Provider == "sec-edgar"))
	})
	if err != nil {
		return nil, err
	}
	listings, err := listedWatchlistIdentities(latest, now)
	if err != nil {
		return nil, err
	}
	coverage := watchlistMarketCoverage(latest, bySymbol, now.Add(-time.Duration(input.MaxMarketAgeHours)*time.Hour))
	for _, entry := range candidates {
		if listings[entry.Symbol] == entry.SecurityID && coverage[entry.Symbol] == (watchlistCoverage{true, true, true}) {
			bindings = append(bindings, jobs.WatchSecurity{Symbol: entry.Symbol, SecurityID: entry.SecurityID})
		}
	}
	slices.SortFunc(bindings, func(a, b jobs.WatchSecurity) int { return strings.Compare(a.Symbol, b.Symbol) })
	return bindings, nil
}

type watchlistListing struct {
	SecurityID  string    `json:"security_id"`
	Status      string    `json:"status"`
	EffectiveAt time.Time `json:"effective_at"`
	SHA256      string    `json:"source_sha256"`
}

func listedWatchlistIdentities(records map[[4]string]interactiveArchiveRecord, now time.Time) (map[string]string, error) {
	type state struct {
		watchlistListing
		symbol string
	}
	type event struct {
		id string
		at time.Time
	}
	latest := make(map[string]state)
	seen := make(map[event]bool)
	for _, observation := range records {
		if observation.Kind != "listing" {
			continue
		}
		var listing watchlistListing
		if json.Unmarshal(observation.Payload, &listing) != nil || listing.SecurityID == "" || listing.EffectiveAt.IsZero() ||
			(listing.Status != "listed" && listing.Status != "delisted") || !entryDigest.MatchString(listing.SHA256) {
			return nil, errors.New("invalid watchlist listing evidence")
		}
		at := listing.EffectiveAt.UTC()
		if at.After(now) {
			continue
		}
		key := event{listing.SecurityID, at}
		if seen[key] {
			return nil, errors.New("ambiguous watchlist listing evidence")
		}
		seen[key] = true
		if at.After(latest[listing.SecurityID].EffectiveAt) {
			latest[listing.SecurityID] = state{listing, observation.Symbol}
		}
	}
	listed := make(map[string]string)
	for id, item := range latest {
		if item.Status == "listed" {
			if _, duplicate := listed[item.symbol]; duplicate {
				listed[item.symbol] = ""
			} else {
				listed[item.symbol] = id
			}
		}
	}
	return listed, nil
}

type watchlistCoverage struct{ price, filing, news bool }

func watchlistMarketCoverage(records map[[4]string]interactiveArchiveRecord, entries map[string]*registryEntry,
	oldestPrice time.Time) map[string]watchlistCoverage {
	coverage := make(map[string]watchlistCoverage)
	for _, record := range records {
		entry := entries[record.Symbol]
		if entry == nil || record.EventTime.Before(entry.EffectiveAt) {
			continue
		}
		current := coverage[record.Symbol]
		if record.Kind == "bar" {
			current.price = current.price || (!record.EventTime.Before(oldestPrice) && interactiveBarMatches(record.Payload, entry.SecurityID))
		} else {
			var identity struct {
				SecurityID *string `json:"security_id"`
				SECCIK     string  `json:"cik"`
			}
			if json.Unmarshal(record.Payload, &identity) != nil {
				continue
			}
			match := identity.SecurityID != nil && *identity.SecurityID == entry.SecurityID
			if record.Kind == "filing" {
				if record.Provider == "sec-edgar" {
					match = entry.SECCIK != nil && *entry.SECCIK == identity.SECCIK && (identity.SecurityID == nil || match)
				}
				current.filing = current.filing || match
			}
			if record.Kind == "news" {
				current.news = current.news || match
			}
		}
		coverage[record.Symbol] = current
	}
	return coverage
}
