package main

import (
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/solana_balance"
)

type settings struct {
	SchemaVersion  string `json:"schema_version"`
	Owner          string `json:"owner"`
	ResearchURL    string `json:"research_url"`
	ArchiveRoot    string `json:"archive_root"`
	MarketInputRef string `json:"market_input_ref"`
	Identity       struct {
		Ref      string `json:"ref"`
		SHA256   string `json:"sha256"`
		Security string `json:"security_id"`
		Holding  string `json:"instrument_id"`
	} `json:"identity"`
	ResearchPolicyVersion string `json:"research_policy_version"`
	MaxPositionPct        string `json:"research_max_position_pct"`
	MaxArchiveAge         string `json:"max_archive_age"`
	Signer                struct {
		Backend      string `json:"backend,omitempty"`
		Address      string `json:"address"`
		User         string `json:"user"`
		HostKey      string `json:"host_key"`
		IdentityFile string `json:"identity_file"`
	} `json:"signer"`
	Buy      jupiter_verify.RoutePolicy       `json:"buy"`
	Sell     jupiter_verify.RoutePolicy       `json:"sell"`
	Research jupiter_autotrade.ResearchConfig `json:"-"`
}

func configuredSigner(config settings, allowDockerHost bool) (*jupiter_autotrade.SSHSigner, error) {
	s := config.Signer
	switch s.Backend {
	case "", "aws_kms":
		return nil, errors.New("KMS automation requires a signer-owned durable budget and is disabled")
	case "windows_dpapi":
		return jupiter_autotrade.NewLocalSSHSigner(s.Address, s.User, s.HostKey, s.IdentityFile, allowDockerHost)
	default:
		return nil, errors.New("unknown autonomous signer backend")
	}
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
	if readBoundedJSON(file, &config) != nil || config.SchemaVersion != "1" || !solana_balance.ValidAddress(config.Owner) ||
		(owner != "" && config.Owner != owner) ||
		!filepath.IsAbs(config.ArchiveRoot) || !fs.ValidPath(config.MarketInputRef) || config.MarketInputRef == "." {
		return settings{}, errors.New("invalid autotrade configuration")
	}
	archiveAge, err := time.ParseDuration(config.MaxArchiveAge)
	if err != nil || archiveAge < time.Hour || archiveAge > 72*time.Hour {
		return settings{}, errors.New("market archive maximum age must be between 1h and 72h")
	}
	config.Research = jupiter_autotrade.ResearchConfig{
		IdentityRegistry: jupiter_autotrade.ResearchReference{Ref: config.Identity.Ref, SHA256: config.Identity.SHA256},
		ArchiveRoot:      config.ArchiveRoot, SecurityID: config.Identity.Security, InstrumentID: config.Identity.Holding,
		PolicyVersion: config.ResearchPolicyVersion, MaxPositionPct: config.MaxPositionPct,
		MaxMarkAge: 15 * time.Second, MaxArchiveAge: archiveAge,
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
	}
	if readBoundedJSON(file, &pointer) != nil || pointer.Version != "0.1" || !fs.ValidPath(pointer.DataManifest.Ref) ||
		pointer.DataManifest.Ref == "." || pointer.DataManifest.Ref == ref || len(pointer.DataManifest.SHA256) != 64 {
		return errors.New("invalid autotrade market publication")
	}
	config.DataManifest = pointer.DataManifest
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
