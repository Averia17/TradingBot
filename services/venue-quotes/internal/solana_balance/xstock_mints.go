package solana_balance

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

const (
	MaxXStockPortfolio = 30
	XStockNVDAMint     = "Xsc9qvGR1efVDFGLrVsmkzv3qi45LTBjeUKSPmx9qEh"

	XStockRegistryRootEnv = "TRADINGBOT_RESEARCH_ARCHIVE_DIR"
	XStockRegistryRefEnv  = "TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_REF"
	XStockRegistryHashEnv = "TRADINGBOT_RESEARCH_IDENTITY_REGISTRY_SHA256"
)

type xStockRegistry struct {
	hash       string
	identities map[string]xStockIdentity
}

type xStockIdentity struct {
	symbol     string
	securityID string
}

var registeredXStocks atomic.Pointer[xStockRegistry]
var stockTicker = regexp.MustCompile(`^[A-Z][A-Z0-9.\-]{0,15}$`)
var errXStockRegistry = errors.New("invalid or unverified Solana stock identity registry")

// ConfigureXStockRegistry loads the same pinned identity document as research.
// Each process keeps the verified identities for its lifetime.
func ConfigureXStockRegistry(getenv func(string) string) error {
	root, ref, digest := getenv(XStockRegistryRootEnv), getenv(XStockRegistryRefEnv), getenv(XStockRegistryHashEnv)
	if ref == "" && digest == "" {
		return nil
	}
	if !filepath.IsAbs(root) || !fs.ValidPath(ref) || ref == "." || len(digest) != 64 {
		return errXStockRegistry
	}
	if registry := registeredXStocks.Load(); registry != nil && registry.hash == digest {
		return nil
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return errXStockRegistry
	}
	defer dir.Close()
	file, err := dir.Open(ref)
	if err != nil {
		return errXStockRegistry
	}
	defer file.Close()
	const limit = 1 << 20
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > limit {
		return errXStockRegistry
	}
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	sum := sha256.Sum256(raw)
	if err != nil || len(raw) > limit || hex.EncodeToString(sum[:]) != digest {
		return errXStockRegistry
	}
	identities, err := readXStockIdentities(raw, time.Now().UTC())
	if err != nil {
		return err
	}
	if !registeredXStocks.CompareAndSwap(nil, &xStockRegistry{hash: digest, identities: identities}) &&
		registeredXStocks.Load().hash != digest {
		return errors.New("restart the service to load a different Solana stock identity registry")
	}
	return nil
}

func readXStockIdentities(raw []byte, now time.Time) (map[string]xStockIdentity, error) {
	var registry struct {
		Version string `json:"schema_version"`
		Entries []struct {
			Symbol      string     `json:"symbol"`
			SecurityID  string     `json:"security_id"`
			EffectiveAt time.Time  `json:"effective_at"`
			AvailableAt time.Time  `json:"available_at"`
			ExpiresAt   *time.Time `json:"expires_at"`
			Instrument  *struct {
				ID       string `json:"instrument_id"`
				Decimals *int   `json:"decimals"`
			} `json:"instrument"`
		} `json:"entries"`
	}
	if json.Unmarshal(bytes.TrimPrefix(raw, []byte{0xef, 0xbb, 0xbf}), &registry) != nil ||
		registry.Version != "0.1" || len(registry.Entries) == 0 || len(registry.Entries) > 1000 {
		return nil, errXStockRegistry
	}
	identities := make(map[string]xStockIdentity)
	seenSymbols := make(map[string]bool)
	seenSecurities := make(map[string]bool)
	for _, entry := range registry.Entries {
		if entry.Instrument == nil || !strings.HasPrefix(entry.Instrument.ID, "solana:") ||
			entry.AvailableAt.After(now) || entry.EffectiveAt.After(now) ||
			(entry.ExpiresAt != nil && !now.Before(*entry.ExpiresAt)) {
			continue
		}
		mint := strings.TrimPrefix(entry.Instrument.ID, "solana:")
		if !ValidAddress(mint) || !stockTicker.MatchString(entry.Symbol) || entry.SecurityID == "" ||
			entry.AvailableAt.IsZero() || entry.EffectiveAt.IsZero() ||
			entry.Instrument.Decimals == nil || *entry.Instrument.Decimals != xStockDecimals ||
			identities[mint].symbol != "" || seenSymbols[entry.Symbol] || seenSecurities[entry.SecurityID] {
			return nil, errXStockRegistry
		}
		identities[mint] = xStockIdentity{symbol: entry.Symbol + "x", securityID: entry.SecurityID}
		seenSymbols[entry.Symbol] = true
		seenSecurities[entry.SecurityID] = true
	}
	return identities, nil
}

// IsXStockMint checks identity only. Execution additionally requires an owner-signed route.
func IsXStockMint(mint string) bool { return XStockSymbol(mint) != "" }

func XStockSymbol(mint string) string {
	if registry := registeredXStocks.Load(); registry != nil {
		return registry.identities[mint].symbol
	}
	// Historical single-instrument API and journal records predate the registry.
	if mint == XStockNVDAMint {
		return "NVDAx"
	}
	return ""
}

// XStockMatchesSecurity checks the exact published registry row for a mint.
func XStockMatchesSecurity(mint, symbol, securityID string) bool {
	if registry := registeredXStocks.Load(); registry != nil {
		return registry.identities[mint] == (xStockIdentity{symbol: symbol + "x", securityID: securityID})
	}
	return false
}
