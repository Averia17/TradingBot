package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/solana_balance"
)

type settings struct {
	SchemaVersion         string                               `json:"schema_version"`
	Owner                 string                               `json:"owner"`
	ResearchURL           string                               `json:"research_url"`
	ArchiveRoot           string                               `json:"archive_root"`
	MarketInputRef        string                               `json:"market_input_ref"`
	ResearchRegistry      *jupiter_autotrade.ResearchReference `json:"research_identity_registry,omitempty"`
	Identity              assetIdentity                        `json:"identity"`
	ResearchPolicyVersion string                               `json:"research_policy_version"`
	LegacyMaxPositionPct  string                               `json:"research_max_position_pct,omitempty"` // Accepted for existing settings files.
	MaxArchiveAge         string                               `json:"max_archive_age"`
	Signer                struct {
		Backend      string `json:"backend,omitempty"`
		Address      string `json:"address"`
		User         string `json:"user"`
		HostKey      string `json:"host_key"`
		IdentityFile string `json:"identity_file"`
	} `json:"signer"`
	Buy      jupiter_verify.RoutePolicy `json:"buy"`
	Sell     jupiter_verify.RoutePolicy `json:"sell"`
	Assets   []assetSettings            `json:"assets,omitempty"`
	Profiles []assetProfile             `json:"-"`
}

type assetIdentity struct {
	Ref      string `json:"ref"`
	SHA256   string `json:"sha256"`
	Security string `json:"security_id"`
	Holding  string `json:"instrument_id"`
}

type assetSettings struct {
	Identity        assetIdentity              `json:"identity"`
	Buy             jupiter_verify.RoutePolicy `json:"buy"`
	Sell            jupiter_verify.RoutePolicy `json:"sell"`
	BuyMaxAccounts  uint8                      `json:"buy_max_accounts,omitempty"`
	SellMaxAccounts uint8                      `json:"sell_max_accounts,omitempty"`
}

type assetProfile struct {
	assetSettings
	Research jupiter_autotrade.ResearchConfig
}

func configuredSigner(config settings) (*jupiter_autotrade.SSHSigner, error) {
	s := config.Signer
	switch s.Backend {
	case "coinbase_cdp":
		return jupiter_autotrade.NewCDPSSHSigner(s.Address, s.User, s.HostKey, s.IdentityFile)
	case "aws_kms":
		return nil, errors.New("AWS KMS automation is disabled")
	default:
		return nil, errors.New("unknown autonomous signer backend")
	}
}

func configuredResearchSource(config settings, getenv func(string) string, token string) (*jupiter_autotrade.ResearchSource, error) {
	if origin := getenv("TRADINGBOT_JUPITER_INTERNAL_RESEARCH_URL"); origin != "" {
		return jupiter_autotrade.NewInternalResearchSource(origin, token)
	}
	return jupiter_autotrade.NewResearchSource(config.ResearchURL, token)
}

func readConfig(path, owner string) (settings, error) {
	var config settings
	if !filepath.IsAbs(path) {
		return config, errors.New("autotrade configuration needs an absolute path")
	}
	file, err := os.Open(path)
	if err != nil {
		return config, errors.New("autotrade configuration unavailable")
	}
	defer file.Close()
	if readBoundedJSON(file, &config) != nil || (config.SchemaVersion != "1" && config.SchemaVersion != "2") || !solana_balance.ValidAddress(config.Owner) ||
		(owner != "" && config.Owner != owner) ||
		!filepath.IsAbs(config.ArchiveRoot) || !fs.ValidPath(config.MarketInputRef) || config.MarketInputRef == "." {
		return settings{}, errors.New("invalid autotrade configuration")
	}
	archiveAge, err := time.ParseDuration(config.MaxArchiveAge)
	if err != nil || archiveAge < time.Hour || archiveAge > 72*time.Hour {
		return settings{}, errors.New("market archive maximum age must be between 1h and 72h")
	}
	if config.SchemaVersion == "1" {
		if len(config.Assets) != 0 || config.Identity.Holding != jupiter_autotrade.ResearchInstrumentID {
			return settings{}, errors.New("invalid legacy NVDAx settings")
		}
		config.Assets = []assetSettings{{Identity: config.Identity, Buy: config.Buy, Sell: config.Sell}}
	} else if len(config.Assets) == 0 || len(config.Assets) > solana_balance.MaxXStockPortfolio || config.Identity != (assetIdentity{}) ||
		config.Buy.Owner != "" || config.Sell.Owner != "" {
		return settings{}, errors.New("multi-asset settings require explicit per-asset route profiles")
	}
	seen := make(map[string]bool, len(config.Assets))
	for _, asset := range config.Assets {
		registry := jupiter_autotrade.ResearchReference{Ref: asset.Identity.Ref, SHA256: asset.Identity.SHA256}
		if config.ResearchRegistry != nil {
			registry = *config.ResearchRegistry
		}
		research := jupiter_autotrade.ResearchConfig{
			IdentityRegistry: registry,
			ArchiveRoot:      config.ArchiveRoot, SecurityID: asset.Identity.Security, InstrumentID: asset.Identity.Holding,
			PolicyVersion: config.ResearchPolicyVersion, MaxPositionPct: "1",
			MaxMarkAge: 15 * time.Second, MaxArchiveAge: archiveAge,
		}
		mint, solanaInstrument := strings.CutPrefix(research.InstrumentID, "solana:")
		if !solanaInstrument || !solana_balance.ValidAddress(mint) || seen[mint] ||
			asset.Buy.Owner != config.Owner || asset.Sell.Owner != config.Owner ||
			asset.Buy.OutputMint != mint || asset.Sell.InputMint != mint ||
			asset.BuyMaxAccounts > 64 || asset.SellMaxAccounts > 64 {
			return settings{}, errors.New("invalid or duplicate autotrade asset identity")
		}
		if config.SchemaVersion == "2" && (asset.Buy.NVDAxCLMM == nil || asset.Sell.NVDAxCLMM == nil ||
			!solana_balance.ValidAddress(asset.Buy.NVDAxCLMM.Pool) || !solana_balance.ValidAddress(asset.Sell.NVDAxCLMM.Pool) ||
			!asset.Buy.NVDAxCLMM.Venue.Supported() || !asset.Sell.NVDAxCLMM.Venue.Supported()) {
			return settings{}, errors.New("both directions require a supported pinned direct pool")
		}
		seen[mint] = true
		config.Profiles = append(config.Profiles, assetProfile{assetSettings: asset, Research: research})
	}
	return config, nil
}

// Reuse the atomic publication that serves scheduled research. Only the data
// manifest pointer is consumed. Policy and balances for signing stay separate.
func readMarketReference(rootPath, ref string, config *jupiter_autotrade.ResearchConfig) error {
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return errors.New("autotrade research archive unavailable")
	}
	defer root.Close()
	file, err := root.Open(ref)
	if err != nil {
		return errors.New("autotrade market publication unavailable")
	}
	defer file.Close()
	var pointer struct {
		Version               string                              `json:"schema_version"`
		DataManifest          jupiter_autotrade.ResearchReference `json:"data_manifest"`
		Policy                json.RawMessage                     `json:"policy"`
		Marks                 json.RawMessage                     `json:"marks"`
		MaxMarketAgeHours     int                                 `json:"max_market_age_hours"`
		StrategyProfile       json.RawMessage                     `json:"strategy_profile"`
		AddOnlyCashReserveBPS int                                 `json:"add_only_cash_reserve_bps"`
		ResearchScope         *jupiter_autotrade.ResearchScope    `json:"research_scope"`
	}
	if readBoundedJSON(file, &pointer) != nil || pointer.Version != "0.1" || !fs.ValidPath(pointer.DataManifest.Ref) ||
		pointer.DataManifest.Ref == "." || pointer.DataManifest.Ref == ref || len(pointer.DataManifest.SHA256) != 64 {
		return errors.New("invalid autotrade market publication")
	}
	if pointer.ResearchScope == nil || !pointer.ResearchScope.Valid() {
		return errors.New("market publication is missing a valid Trading API watchlist")
	}
	config.DataManifest = pointer.DataManifest
	config.Scope = pointer.ResearchScope
	return nil
}

func readBoundedJSON(file *os.File, destination any) error {
	const limit = 256 << 10
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > limit {
		return errors.New("invalid settings file")
	}
	reader := &io.LimitedReader{R: file, N: limit + 1}
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF || reader.N == 0 {
		return errors.New("invalid settings JSON")
	}
	return nil
}
