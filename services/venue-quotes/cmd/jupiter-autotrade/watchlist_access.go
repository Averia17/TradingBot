package main

import (
	"encoding/json"
	"errors"
	"io"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/solana_balance"
)

type watchlistAccess struct {
	jupiter_autotrade.ResearchSecurityBinding
	InstrumentID string `json:"instrument_id,omitempty"`
	Buy          string `json:"buy"`
	Sell         string `json:"sell"`
}

func writeWatchlistAccess(getenv func(string) string, output io.Writer) error {
	policy, err := jupiter_signer_runtime.ReadOwnerPolicy(getenv)
	if err != nil {
		return err
	}
	config, err := readConfig(getenv(configEnv), policy.Owner())
	if err != nil {
		return err
	}
	if config.SchemaVersion != "2" {
		return errors.New("watchlist access requires portfolio route settings")
	}
	research := config.Profiles[0].Research
	if err := readMarketReference(research.ArchiveRoot, config.MarketInputRef, &research); err != nil {
		return err
	}
	profiles := make(map[string]assetProfile, len(config.Profiles))
	for _, profile := range config.Profiles {
		profiles[profile.Research.SecurityID] = profile
	}
	rows := make([]watchlistAccess, 0, len(research.Scope.Securities))
	for _, binding := range research.Scope.Securities {
		row := watchlistAccess{ResearchSecurityBinding: binding, Buy: "not_configured", Sell: "not_configured"}
		if profile, exists := profiles[binding.SecurityID]; exists {
			row.InstrumentID = profile.Research.InstrumentID
			row.Buy, row.Sell = "not_authorized", "not_authorized"
			if !solana_balance.XStockMatchesSecurity(profile.Research.AssetMint(), binding.Symbol, binding.SecurityID) {
				row.Buy, row.Sell = "identity_unavailable", "identity_unavailable"
			} else {
				if policy.AllowsAutomationRoute(profile.Buy) {
					row.Buy = "authorized"
				}
				if policy.AllowsAutomationRoute(profile.Sell) {
					row.Sell = "authorized"
				}
			}
		}
		rows = append(rows, row)
	}
	return json.NewEncoder(output).Encode(struct {
		WatchlistRevision int64             `json:"watchlist_revision"`
		PolicySHA256      string            `json:"policy_sha256"`
		Securities        []watchlistAccess `json:"securities"`
	}{research.Scope.WatchlistRevision, policy.SHA256(), rows})
}
