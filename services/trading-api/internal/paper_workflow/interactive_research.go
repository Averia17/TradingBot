package paper_workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"time"

	"tradingbot/trading-api/internal/accounts"
	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/jobs"
	"tradingbot/trading-api/internal/paper_risk"
)

var (
	ErrNoInteractiveResearchTargets  = errors.New("paper account and watchlist are empty")
	ErrInteractiveAccountUnavailable = errors.New("could not read consistent PAPER account state")
	ErrInteractiveMarketUnavailable  = errors.New("could not verify current research market data")
)

type InteractiveResearch struct {
	archiveRoot string
	inputRef    string
	registry    ArchiveReference
}

type PreparedInteractiveResearch struct {
	Portfolio             contract.Portfolio
	AccountVersion        int64
	PolicyVersion         string
	StrategyProfile       contract.ResearchStrategyProfile
	AddOnlyCashReserveBPS contract.AddOnlyCashReserveBPS
	MarketAsOf            time.Time
	DataManifest          ArchiveReference
	IdentityRegistry      ArchiveReference
	Bindings              []BoundSecurity
}

// NewInteractiveResearch uses a configured owner input published under the same
// archive root used by the prepared-provider worker.
func NewInteractiveResearch(archiveRoot, inputRef string, registry ArchiveReference) (*InteractiveResearch, error) {
	if archiveRoot == "" || !archivePathPattern.MatchString(inputRef) || !fs.ValidPath(inputRef) ||
		!validArchiveReference(registry) || inputRef == registry.Ref {
		return nil, errors.New("invalid interactive research archive configuration")
	}
	return &InteractiveResearch{archiveRoot, inputRef, registry}, nil
}

type interactiveMarketInput struct {
	Version               string                           `json:"schema_version"`
	Policy                json.RawMessage                  `json:"policy"`
	Marks                 json.RawMessage                  `json:"marks"`
	DataManifest          ArchiveReference                 `json:"data_manifest"`
	MaxMarketAgeHours     int                              `json:"max_market_age_hours"`
	StrategyProfile       contract.ResearchStrategyProfile `json:"strategy_profile,omitempty"`
	AddOnlyCashReserveBPS contract.AddOnlyCashReserveBPS   `json:"add_only_cash_reserve_bps,omitempty"`
	ResearchScope         json.RawMessage                  `json:"research_scope,omitempty"`
}

// Prepare reads the current versioned PAPER account and the latest owner
// publication, then freezes their cutoff and immutable data references.
func (p *InteractiveResearch) Prepare(ctx context.Context, ledger EntryLedger, accountID string, now time.Time,
	watch []jobs.WatchSecurity) (PreparedInteractiveResearch, error) {
	if ledger == nil || !uuidPattern.MatchString(accountID) || now.IsZero() || len(watch) > jobs.MaxPortfolioResearchTargets {
		return PreparedInteractiveResearch{}, ErrInvalid
	}
	asOf := now.UTC().Truncate(time.Microsecond)
	account, err := ledger.GetAccount(ctx, accountID)
	if err != nil {
		return PreparedInteractiveResearch{}, fmt.Errorf("%w: %w", ErrInteractiveAccountUnavailable, err)
	}
	if account.ID != accountID || account.Version < 1 {
		return PreparedInteractiveResearch{}, fmt.Errorf("%w: %w", ErrInteractiveAccountUnavailable, accounts.ErrStale)
	}
	if len(account.Positions) == 0 && len(watch) == 0 {
		return PreparedInteractiveResearch{}, ErrNoInteractiveResearchTargets
	}
	events, err := ledger.Events(ctx, account.ID, account.Version-1, 1)
	if err != nil {
		return PreparedInteractiveResearch{}, fmt.Errorf("%w: %w", ErrInteractiveAccountUnavailable, err)
	}
	if len(events) != 1 || events[0].AccountVersion != account.Version || events[0].RecordedAt.IsZero() || events[0].RecordedAt.After(asOf) {
		return PreparedInteractiveResearch{}, fmt.Errorf("%w: %w", ErrInteractiveAccountUnavailable, accounts.ErrStale)
	}
	root, err := os.OpenRoot(p.archiveRoot)
	if err != nil {
		return PreparedInteractiveResearch{}, errors.New("open interactive research archive root failed")
	}
	defer root.Close()
	input, err := p.marketInput(root)
	if err != nil {
		return PreparedInteractiveResearch{}, err
	}
	snapshot := SnapshotContext{AccountID: accountID, SnapshotVersion: account.Version}
	snapshot.Policy, err = interactiveResearchPolicy(input.Policy)
	if err != nil {
		return PreparedInteractiveResearch{}, err
	}
	snapshot.Marks, err = interactiveHeldMarks(input.Marks, account.Positions)
	if err != nil {
		return PreparedInteractiveResearch{}, err
	}
	portfolio, err := snapshotPortfolio(account, snapshot, asOf, len(account.Positions) == 0)
	if err != nil {
		return PreparedInteractiveResearch{}, err
	}
	registry, err := readIdentityRegistry(root, p.registry)
	if err != nil {
		return PreparedInteractiveResearch{}, err
	}
	entries, err := interactiveResearchEntries(registry, account, snapshot.Policy, watch, asOf)
	if err != nil {
		return PreparedInteractiveResearch{}, err
	}
	marketAsOf, err := verifyInteractiveMarket(root, input.DataManifest, entries, asOf, time.Duration(input.MaxMarketAgeHours)*time.Hour)
	if err != nil {
		return PreparedInteractiveResearch{}, fmt.Errorf("%w: %w", ErrInteractiveMarketUnavailable, err)
	}
	if err := ctx.Err(); err != nil {
		return PreparedInteractiveResearch{}, err
	}
	bindings := make([]BoundSecurity, 0, len(entries))
	for _, entry := range entries {
		binding := BoundSecurity{Symbol: entry.Symbol, SecurityID: entry.SecurityID, ExpiresAt: entry.ExpiresAt}
		if entry.Instrument != nil {
			binding.Instrument = *entry.Instrument
		}
		bindings = append(bindings, binding)
	}
	return PreparedInteractiveResearch{Portfolio: portfolio, AccountVersion: account.Version, PolicyVersion: snapshot.Policy.Version,
		StrategyProfile: input.StrategyProfile, AddOnlyCashReserveBPS: input.AddOnlyCashReserveBPS,
		MarketAsOf: marketAsOf, DataManifest: input.DataManifest,
		IdentityRegistry: p.registry, Bindings: bindings}, nil
}

// CollectionTargets resolves the same identities as Prepare without requiring
// current quotes or valued holdings before the collector can refresh the data.
func (p *InteractiveResearch) CollectionTargets(account accounts.Account, watch []jobs.WatchSecurity, now time.Time) ([]jobs.WatchSecurity, error) {
	root, err := os.OpenRoot(p.archiveRoot)
	if err != nil {
		return nil, errors.New("open interactive research archive root failed")
	}
	defer root.Close()
	input, err := p.marketInput(root)
	if err != nil {
		return nil, err
	}
	policy, err := interactiveResearchPolicy(input.Policy)
	if err != nil {
		return nil, err
	}
	registry, err := readIdentityRegistry(root, p.registry)
	if err != nil {
		return nil, err
	}
	entries, err := interactiveResearchEntries(registry, account, policy, watch, now)
	if err != nil {
		return nil, err
	}
	securities := make([]jobs.WatchSecurity, 0, len(entries))
	for _, entry := range entries {
		securities = append(securities, jobs.WatchSecurity{Symbol: entry.Symbol, SecurityID: entry.SecurityID})
	}
	return securities, nil
}

func interactiveResearchPolicy(raw json.RawMessage) (paper_risk.Policy, error) {
	var policy paper_risk.Policy
	if contract.Decode(raw, contract.PaperRiskPolicy, &policy) != nil || !scheduleName.MatchString(policy.Version) {
		return policy, errors.New("invalid interactive research policy")
	}
	return policy, nil
}

func (p *InteractiveResearch) marketInput(root *os.Root) (interactiveMarketInput, error) {
	input, err := readInteractiveMarketInput(root, p.inputRef)
	if err != nil {
		return interactiveMarketInput{}, err
	}
	if input.DataManifest.Ref == p.inputRef || !independentEntryRefs(input.DataManifest, p.registry) {
		return interactiveMarketInput{}, errors.New("research inputs require separate market and registry files")
	}
	return input, nil
}

// Interactive research uses marks only to value actual holdings. The rest of the
// watchlist has its own archived market-data freshness check.
func interactiveHeldMarks(raw json.RawMessage, positions []accounts.Position) ([]paper_risk.Mark, error) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || items == nil {
		return nil, errors.New("invalid interactive research marks")
	}
	if len(items) == 0 {
		return nil, nil
	}
	var marks []paper_risk.Mark
	if contract.Decode(raw, contract.PaperMarks, &marks) != nil {
		return nil, errors.New("invalid interactive research marks")
	}
	held := make(map[accounts.Instrument]struct{}, len(positions))
	for _, position := range positions {
		held[position.Instrument] = struct{}{}
	}
	return slices.DeleteFunc(marks, func(mark paper_risk.Mark) bool {
		_, ok := held[mark.Instrument]
		return !ok
	}), nil
}

func readInteractiveMarketInput(root *os.Root, ref string) (interactiveMarketInput, error) {
	var input interactiveMarketInput
	const maxInputBytes = 256 << 10
	raw, err := readInteractiveResearchFile(root, ref, maxInputBytes)
	if err != nil || contract.Decode(raw, nil, &input) != nil || input.Version != "0.1" || !validArchiveReference(input.DataManifest) ||
		input.MaxMarketAgeHours < 1 || input.MaxMarketAgeHours > 168 {
		return interactiveMarketInput{}, errors.New("invalid or unavailable owner research input")
	}
	return input, nil
}

func readInteractiveResearchFile(root *os.Root, ref string, limit int64) ([]byte, error) {
	info, err := root.Stat(ref)
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("research input must be a bounded regular file")
	}
	file, err := root.Open(ref)
	if err != nil {
		return nil, errors.New("open research input failed")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(raw)) > limit {
		return nil, errors.New("read research input failed")
	}
	return raw, nil
}

func interactiveResearchEntries(registry identityRegistry, account accounts.Account, policy paper_risk.Policy,
	watch []jobs.WatchSecurity, cutoff time.Time) ([]*registryEntry, error) {
	policySymbols := make(map[accounts.Instrument]string, len(policy.Instruments))
	for _, rule := range policy.Instruments {
		policySymbols[rule.Instrument] = rule.Symbol
	}
	entries := make([]*registryEntry, 0, len(account.Positions)+len(watch))
	seen := make(map[string]string, cap(entries))
	for _, position := range account.Positions {
		symbol := policySymbols[position.Instrument]
		entry := interactiveHeldEntry(registry, symbol, position.Instrument, cutoff)
		if entry == nil {
			return nil, fmt.Errorf("no unambiguous active identity for held security %s", symbol)
		}
		entries = append(entries, entry)
		seen[entry.Symbol] = entry.SecurityID
	}
	for _, binding := range watch {
		if id, present := seen[binding.Symbol]; present {
			if id == binding.SecurityID {
				continue
			}
			return nil, fmt.Errorf("watched and held identities disagree for %s", binding.Symbol)
		}
		entry := registry.lookup(ResearchSecurityBinding{Symbol: binding.Symbol, SecurityID: binding.SecurityID}, cutoff)
		if entry == nil {
			return nil, fmt.Errorf("no unambiguous active identity for watched security %s", binding.Symbol)
		}
		entries = append(entries, entry)
		seen[entry.Symbol] = entry.SecurityID
	}
	if len(entries) > jobs.MaxPortfolioResearchTargets {
		return nil, errors.New("portfolio and watchlist exceed interactive research target limit")
	}
	return entries, nil
}

func interactiveHeldEntry(registry identityRegistry, symbol string, instrument accounts.Instrument, cutoff time.Time) *registryEntry {
	for i := range registry.Entries {
		entry := &registry.Entries[i]
		if entry.Symbol != symbol || entry.Instrument == nil || *entry.Instrument != instrument || !entry.activeAt(cutoff) {
			continue
		}
		for _, prior := range registry.Entries {
			if prior.Instrument != nil && prior.Instrument.ID == instrument.ID &&
				!prior.AvailableAt.After(cutoff) && !prior.EffectiveAt.After(cutoff) &&
				(prior.SecurityID != entry.SecurityID || *prior.Instrument != instrument) {
				return nil
			}
		}
		return registry.lookup(entry.ResearchSecurityBinding, cutoff)
	}
	return nil
}
