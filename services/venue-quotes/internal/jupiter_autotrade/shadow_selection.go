package jupiter_autotrade

import (
	"encoding/json"
	"math/big"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	shadowPolicy   = "fresh_catalyst_positive_move_v1"
	shadowEventAge = 24 * time.Hour
	shadowTradeAge = 90 * time.Minute
	shadowCloseAge = 7 * 24 * time.Hour
)

type ShadowAsset struct {
	Symbol           string            `json:"symbol"`
	SecurityID       string            `json:"security_id"`
	Mint             string            `json:"mint"`
	IdentityRegistry ResearchReference `json:"identity_registry"`
}

type shadowFact struct {
	Kind       string    `json:"kind"`
	Provider   string    `json:"provider"`
	ID         string    `json:"record_id"`
	Revision   int       `json:"revision"`
	EventTime  time.Time `json:"event_time"`
	IngestedAt time.Time `json:"ingested_at"`
}

type shadowCandidate struct {
	ShadowAsset
	Status   string      `json:"status"`
	Catalyst *shadowFact `json:"catalyst,omitempty"`
	Trade    *shadowFact `json:"trade,omitempty"`
	Close    *shadowFact `json:"close,omitempty"`
	MoveBPS  string      `json:"move_bps,omitempty"`
}

type shadowSelection struct {
	Policy     string            `json:"policy"`
	Status     string            `json:"status"`
	Selected   *ShadowAsset      `json:"selected,omitempty"`
	Candidates []shadowCandidate `json:"candidates,omitempty"`
}

type shadowPayload struct {
	SecurityID string    `json:"security_id"`
	CIK        string    `json:"cik"`
	Status     string    `json:"status"`
	Effective  time.Time `json:"effective_at"`
	Currency   string    `json:"currency"`
	QuoteType  string    `json:"quote_type"`
	TimeBasis  string    `json:"event_time_basis"`
	Price      string    `json:"price_usd"`
	Close      string    `json:"close"`
	Form       string    `json:"form"`
}

func selectShadow(job ResearchJob, rootPath string, profiles []ResearchConfig, baseline ShadowAsset) shadowSelection {
	selection := shadowSelection{Policy: shadowPolicy, Status: "no_candidate"}
	if job.NVDAx != 0 {
		selection.Status, selection.Selected = "review_held_position", &baseline
		return selection
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		selection.Status = "archive_unavailable"
		return selection
	}
	defer root.Close()
	rows, err := readResearchArchive(root, job.Request.DataManifest)
	if err != nil {
		selection.Status = "archive_unavailable"
		return selection
	}
	cutoff := job.Request.Portfolio.AsOf
	var best *shadowCandidate
	var bestMove *big.Rat
	for _, profile := range profiles {
		candidate := shadowCandidate{
			ShadowAsset: ShadowAsset{Symbol: profile.symbol(), SecurityID: profile.SecurityID,
				Mint: profile.AssetMint(), IdentityRegistry: profile.IdentityRegistry},
			Status: "identity_unavailable",
		}
		entry, err := readResearchRegistry(root, profile, cutoff)
		if err == nil {
			var move *big.Rat
			candidate, move = scoreShadowCandidate(candidate, entry, rows, cutoff)
			if move != nil && (best == nil || candidate.Catalyst.EventTime.After(best.Catalyst.EventTime) ||
				candidate.Catalyst.EventTime.Equal(best.Catalyst.EventTime) &&
					(move.Cmp(bestMove) > 0 || move.Cmp(bestMove) == 0 && candidate.Symbol < best.Symbol)) {
				best, bestMove = &candidate, move
			}
		}
		selection.Candidates = append(selection.Candidates, candidate)
	}
	if best != nil {
		selection.Status, selection.Selected = "selected", &best.ShadowAsset
	}
	return selection
}

func scoreShadowCandidate(candidate shadowCandidate, entry researchRegistryEntry, rows []researchArchiveBar, cutoff time.Time) (shadowCandidate, *big.Rat) {
	latest := make(map[[3]string]researchArchiveBar)
	seen := make(map[struct {
		key      [3]string
		revision int
	}]bool)
	for _, row := range rows {
		if row.Symbol != entry.Symbol || row.IngestedAt.After(cutoff) ||
			(row.Kind != "bar" && row.Kind != "listing" && row.Kind != "news" && row.Kind != "filing") {
			continue
		}
		if row.EventTime.IsZero() || row.AvailableAt.Before(row.EventTime) || row.IngestedAt.Before(row.AvailableAt) ||
			!researchIDPattern.MatchString(row.ID) || !researchIDPattern.MatchString(row.Provider) || row.Revision < 1 {
			candidate.Status = "invalid_archive_records"
			return candidate, nil
		}
		key := [3]string{row.Kind, row.Provider, row.ID}
		revision := struct {
			key      [3]string
			revision int
		}{key, row.Revision}
		if seen[revision] {
			candidate.Status = "ambiguous_archive_records"
			return candidate, nil
		}
		seen[revision] = true
		if row.Revision > latest[key].Revision {
			latest[key] = row
		}
	}
	var listedAt time.Time
	var listed, ambiguous bool
	for _, row := range latest {
		if row.Kind != "listing" || row.Provider != entry.UniverseProvider {
			continue
		}
		var payload shadowPayload
		if json.Unmarshal(row.Payload, &payload) != nil || payload.SecurityID != entry.SecurityID ||
			payload.Effective.IsZero() || payload.Effective.After(cutoff) {
			continue
		}
		if payload.Effective.After(listedAt) {
			listedAt, listed, ambiguous = payload.Effective, payload.Status == "listed", false
		} else if payload.Effective.Equal(listedAt) {
			ambiguous = true
		}
	}
	if !listed || ambiguous {
		candidate.Status = "listing_unavailable"
		return candidate, nil
	}
	var price, close *big.Rat
	for _, row := range latest {
		var payload shadowPayload
		if row.EventTime.Before(entry.EffectiveAt) || row.EventTime.Before(listedAt) ||
			json.Unmarshal(row.Payload, &payload) != nil || payload.SecurityID != entry.SecurityID {
			continue
		}
		sec := row.Provider == "sec-edgar" && entry.SECCIK != nil && payload.CIK == *entry.SECCIK
		if !slices.Contains(entry.Providers, row.Provider) && !(row.Kind == "filing" && sec) {
			continue
		}
		switch {
		case row.Kind == "news" || row.Kind == "filing" && slices.Contains([]string{"8-K", "6-K", "10-Q", "10-K"}, strings.SplitN(payload.Form, "/", 2)[0]):
			if cutoff.Sub(row.EventTime) <= shadowEventAge && newerShadowFact(row, candidate.Catalyst) {
				candidate.Catalyst = asShadowFact(row)
			}
		case row.Kind == "bar" && row.Provider == "yahoo-finance" && payload.Currency == "USD":
			switch {
			case row.ID == "market-price" && payload.QuoteType == "regular_market_last_trade" && cutoff.Sub(row.EventTime) <= shadowTradeAge:
				if value, ok := parseResearchPrice(payload.Price); ok {
					price, candidate.Trade = value, asShadowFact(row)
				}
			case row.ID == "completed-daily-technical" && payload.TimeBasis == "daily_bar_label" && cutoff.Sub(row.EventTime) <= shadowCloseAge:
				if value, ok := parseResearchPrice(payload.Close); ok {
					close, candidate.Close = value, asShadowFact(row)
				}
			}
		}
	}
	switch {
	case candidate.Catalyst == nil:
		candidate.Status = "no_fresh_catalyst"
	case price == nil || close == nil || candidate.Trade.EventTime.Before(candidate.Catalyst.EventTime) ||
		!candidate.Trade.EventTime.After(candidate.Close.EventTime):
		candidate.Status = "market_confirmation_unavailable"
	default:
		move := new(big.Rat).Mul(new(big.Rat).Sub(new(big.Rat).Quo(price, close), big.NewRat(1, 1)), big.NewRat(10_000, 1))
		candidate.MoveBPS = move.FloatString(4)
		if move.Sign() > 0 {
			candidate.Status = "eligible"
			return candidate, move
		}
		candidate.Status = "no_positive_move"
	}
	return candidate, nil
}

func asShadowFact(row researchArchiveBar) *shadowFact {
	return &shadowFact{row.Kind, row.Provider, row.ID, row.Revision, row.EventTime, row.IngestedAt}
}

func newerShadowFact(row researchArchiveBar, prior *shadowFact) bool {
	return prior == nil || row.EventTime.After(prior.EventTime) || row.EventTime.Equal(prior.EventTime) &&
		(row.Provider < prior.Provider || row.Provider == prior.Provider && row.ID < prior.ID)
}
