package jupiter_autotrade

import "regexp"

const maxResearchSymbols = 30

var researchSymbolPattern = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,15}$`)

// ResearchScope is the watchlist revision published with the market manifest.
type ResearchScope struct {
	WatchlistRevision int64                     `json:"watchlist_revision"`
	Securities        []ResearchSecurityBinding `json:"securities"`
}

func (scope ResearchScope) Valid() bool {
	return scope.WatchlistRevision >= 0 && validResearchBindings(scope.Securities)
}

func validResearchBindings(bindings []ResearchSecurityBinding) bool {
	if len(bindings) == 0 || len(bindings) > maxResearchSymbols {
		return false
	}
	symbols := make(map[string]bool, len(bindings))
	identities := make(map[string]bool, len(bindings))
	for _, binding := range bindings {
		if !researchSymbolPattern.MatchString(binding.Symbol) || !researchIDPattern.MatchString(binding.SecurityID) ||
			symbols[binding.Symbol] || identities[binding.SecurityID] {
			return false
		}
		symbols[binding.Symbol] = true
		identities[binding.SecurityID] = true
	}
	return true
}

func (config ResearchConfig) bindings() ([]ResearchSecurityBinding, bool) {
	selected := ResearchSecurityBinding{Symbol: config.symbol(), SecurityID: config.SecurityID}
	if config.Scope == nil {
		return []ResearchSecurityBinding{selected}, validResearchBindings([]ResearchSecurityBinding{selected})
	}
	if !config.Scope.Valid() {
		return nil, false
	}
	for _, binding := range config.Scope.Securities {
		if binding == selected {
			return config.Scope.Securities, true
		}
	}
	return nil, false
}

func (job ResearchJob) executionBinding() (ResearchSecurityBinding, bool) {
	if job.ExecutionSymbol == "" && len(job.Request.Bindings) == 1 {
		return job.Request.Bindings[0], true
	}
	for _, binding := range job.Request.Bindings {
		if binding.Symbol == job.ExecutionSymbol {
			return binding, true
		}
	}
	return ResearchSecurityBinding{}, false
}
