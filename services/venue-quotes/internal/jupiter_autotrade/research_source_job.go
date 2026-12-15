package jupiter_autotrade

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	ResearchInstrumentID = "solana:" + solana_balance.XStockNVDAMint
	researchJobVersion   = "0.3"
	researchStrategy     = "swing_3d_v1"
	portfolioStrategy    = "jupiter_portfolio_v1"
)

var (
	researchIDPattern      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	researchPathPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]{0,511}$`)
	researchHashPattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	researchUUIDPattern    = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	researchWireDecimal    = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,11})(?:\.[0-9]{1,8})?$`)
	researchPriceDecimal   = regexp.MustCompile(`^(?:0|[1-9][0-9]{0,11})(?:\.[0-9]{1,256})?$`)
	errResearchInput       = errors.New("invalid live wallet research inputs")
	ErrResearchJobConflict = errors.New("research job conflicts with the immutable wallet snapshot")
)

type ResearchReference struct {
	Ref    string `json:"ref"`
	SHA256 string `json:"sha256"`
}

type ResearchConfig struct {
	ArchiveRoot      string
	DataManifest     ResearchReference
	IdentityRegistry ResearchReference
	SecurityID       string
	InstrumentID     string
	PolicyVersion    string
	MaxPositionPct   string
	MaxMarkAge       time.Duration
	MaxArchiveAge    time.Duration
	Scope            *ResearchScope
	TradableMints    []string
}

// AssetMint resolves the exact registered Solana instrument in the research binding.
func (config ResearchConfig) AssetMint() string {
	mint, ok := strings.CutPrefix(config.InstrumentID, "solana:")
	if !ok || !solana_balance.IsXStockMint(mint) {
		return ""
	}
	return mint
}

func (config ResearchConfig) symbol() string {
	return strings.TrimSuffix(solana_balance.XStockSymbol(config.AssetMint()), "x")
}

// ResearchSnapshot is the exact trading wallet state frozen for a scheduled
// job. MarkUSD prices 10^8 raw xStock units, without ScaledUI normalization.
type ResearchSnapshot struct {
	Owner          string
	SnapshotSHA256 string
	USDCUSD        string
	MarkUSD        string
	AsOf           time.Time
	Slot           time.Time
	MarkObservedAt time.Time
	USDC           uint64
	ReservedUSDC   uint64
	NVDAx          uint64
}

// ResearchJob freezes the projection submitted to durable Trading API storage.
// Replaying the same occurrence with different input conflicts on its job ID.
type ResearchJob struct {
	ID              string             `json:"id"`
	Owner           string             `json:"owner"`
	SnapshotSHA256  string             `json:"snapshot_sha256"`
	BindingSHA256   string             `json:"binding_sha256"`
	Slot            time.Time          `json:"slot"`
	ValidUntil      time.Time          `json:"valid_until"`
	USDCUSD         string             `json:"usdc_usd"`
	MarkUSD         string             `json:"nvdax_usd,omitempty"`
	USDC            uint64             `json:"usdc_raw,string"`
	ReservedUSDC    uint64             `json:"reserved_usdc_raw,string,omitempty"`
	NVDAx           uint64             `json:"nvdax_raw,string"`
	ExecutionSymbol string             `json:"execution_symbol,omitempty"`
	TradableMints   []string           `json:"tradable_mints,omitempty"`
	Request         researchJobRequest `json:"request"`
}

type researchJobRequest struct {
	Version             string                    `json:"job_schema_version"`
	AnalysisMode        string                    `json:"analysis_mode"`
	StrategyProfile     string                    `json:"strategy_profile"`
	ID                  string                    `json:"job_id"`
	Portfolio           researchPortfolioSnapshot `json:"portfolio"`
	RequestedSymbols    []string                  `json:"requested_symbols"`
	DataManifest        ResearchReference         `json:"data_manifest"`
	PolicyVersion       string                    `json:"policy_version"`
	MaxLLMCalls         int                       `json:"max_llm_calls"`
	IdentityRegistry    ResearchReference         `json:"identity_registry"`
	Bindings            []ResearchSecurityBinding `json:"security_bindings"`
	FollowUpObservation *FollowUpObservation      `json:"follow_up_observation,omitempty"`
}

type researchPortfolioSnapshot struct {
	ID             string             `json:"snapshot_id"`
	AsOf           time.Time          `json:"as_of"`
	Currency       string             `json:"currency"`
	CashAsset      string             `json:"cash_asset"`
	Cash           string             `json:"cash_usd"`
	ReservedCash   string             `json:"reserved_cash_usd"`
	MaxPositionPct string             `json:"max_position_pct"`
	Positions      []researchPosition `json:"positions"`
}

type ResearchSecurityBinding struct {
	Symbol     string `json:"symbol"`
	SecurityID string `json:"security_id"`
}

type researchPosition struct {
	Symbol       string `json:"symbol"`
	InstrumentID string `json:"instrument_id"`
	Quantity     string `json:"quantity"`
	MarkUSD      string `json:"mark_price_usd"`
}

func BuildResearchJob(config ResearchConfig, balance ResearchSnapshot) (ResearchJob, error) {
	asOf := balance.AsOf.UTC().Truncate(time.Microsecond)
	markAt := balance.MarkObservedAt.UTC().Truncate(time.Microsecond)
	stableRate, stableValid := parseResearchPrice(balance.USDCUSD)
	available, availableValid := solana_balance.UnreservedAmount(balance.USDC, balance.ReservedUSDC)
	mark, markValid := parseResearchPrice(balance.MarkUSD)
	markRequired := balance.NVDAx != 0 || len(config.TradableMints) == 0
	if !solana_balance.ValidAddress(balance.Owner) || !researchHashPattern.MatchString(balance.SnapshotSHA256) ||
		asOf.IsZero() || balance.Slot.IsZero() || asOf.Before(balance.Slot) ||
		!stableValid || (markRequired && !markValid) || !availableValid || markAt.IsZero() || markAt.After(asOf) ||
		!asOf.Before(markAt.Add(config.MaxMarkAge)) {
		return ResearchJob{}, errResearchInput
	}
	marketUntil, err := validateResearchConfig(config, asOf)
	if err != nil {
		return ResearchJob{}, err
	}
	symbol := config.symbol()
	bindings, ok := config.bindings()
	if !ok {
		return ResearchJob{}, errResearchInput
	}
	symbols := make([]string, len(bindings))
	for i, binding := range bindings {
		symbols[i] = binding.Symbol
	}

	cash, reserved := researchCash(balance.USDC, available, stableRate)
	positions := []researchPosition{}
	if balance.NVDAx > 0 {
		quantity := researchRawUnits(balance.NVDAx, 8)
		// SELL's notional must equal the full marked value under the research
		// protocol, which has at most eight decimal places. Preserve every raw
		// unit and floor the mark to the most precise representable value.
		markUSD := researchRepresentableMark(quantity, mark)
		if markUSD == "" {
			return ResearchJob{}, errResearchInput
		}
		positions = append(positions, researchPosition{symbol, config.InstrumentID, formatResearchDecimal(quantity, 8), markUSD})
	}
	if !researchWireDecimal.MatchString(cash) {
		return ResearchJob{}, errResearchInput
	}
	job := ResearchJob{
		Owner: balance.Owner, SnapshotSHA256: balance.SnapshotSHA256, Slot: balance.Slot.UTC(),
		ValidUntil: marketUntil.UTC(), ExecutionSymbol: symbol,
		TradableMints: slices.Clone(config.TradableMints),
		USDCUSD:       balance.USDCUSD, MarkUSD: balance.MarkUSD, USDC: balance.USDC, ReservedUSDC: balance.ReservedUSDC, NVDAx: balance.NVDAx,
		Request: researchJobRequest{
			Version: researchJobVersion, AnalysisMode: "prepared_provider", StrategyProfile: researchStrategy,
			Portfolio: researchPortfolioSnapshot{
				AsOf: asOf, Currency: "USD", CashAsset: "USDC", Cash: cash,
				ReservedCash: reserved, MaxPositionPct: config.MaxPositionPct, Positions: positions,
			},
			RequestedSymbols: symbols, DataManifest: config.DataManifest,
			PolicyVersion: config.PolicyVersion, MaxLLMCalls: 1, IdentityRegistry: config.IdentityRegistry,
			Bindings: slices.Clone(bindings),
		},
	}
	if len(job.TradableMints) != 0 {
		job.Request.StrategyProfile = portfolioStrategy
		if !job.validTradeScope() {
			return ResearchJob{}, errResearchInput
		}
	}
	job.ID = job.occurrenceID()
	job.Request.ID = job.ID
	job.Request.Portfolio.ID = job.snapshotID()
	job.BindingSHA256 = job.bindingSHA()
	return job, nil
}

func researchCash(total, available uint64, rate *big.Rat) (string, string) {
	// Round both total and spendable dollars down. The difference preserves a
	// conservative spendable limit even when the price has extra precision.
	gross := researchFloorRaw(new(big.Rat).Mul(researchRawUnits(total, 6), rate), 8)
	free := researchFloorRaw(new(big.Rat).Mul(researchRawUnits(available, 6), rate), 8)
	locked := new(big.Int).Sub(gross, free)
	return formatResearchDecimal(new(big.Rat).SetFrac(gross, researchPowerTen(8)), 8),
		formatResearchDecimal(new(big.Rat).SetFrac(locked, researchPowerTen(8)), 8)
}

// ValidateResearchConfig verifies the owner-published archive and exact xStock
// identity without reading the wallet, queuing a job or contacting a model.
func ValidateResearchConfig(config ResearchConfig, cutoff time.Time) error {
	_, err := validateResearchConfig(config, cutoff.UTC())
	return err
}

func validateResearchConfig(config ResearchConfig, cutoff time.Time) (time.Time, error) {
	if config.Scope == nil || !config.Scope.Valid() {
		return time.Time{}, errors.New("live wallet research requires the published Trading API watchlist")
	}
	maxPosition, positionValid := parseResearchAmount(config.MaxPositionPct)
	if cutoff.IsZero() || !positionValid || maxPosition.Sign() <= 0 || maxPosition.Cmp(big.NewRat(1, 1)) > 0 ||
		!filepath.IsAbs(config.ArchiveRoot) || config.MaxArchiveAge <= 0 || config.MaxMarkAge <= 0 ||
		config.AssetMint() == "" || !researchIDPattern.MatchString(config.SecurityID) ||
		!researchIDPattern.MatchString(config.PolicyVersion) || !config.DataManifest.valid() ||
		!config.IdentityRegistry.valid() || config.DataManifest.Ref == config.IdentityRegistry.Ref {
		return time.Time{}, errResearchInput
	}
	return researchArchiveValidity(config, cutoff)
}

func (ref ResearchReference) valid() bool {
	return researchPathPattern.MatchString(ref.Ref) && fs.ValidPath(ref.Ref) && researchHashPattern.MatchString(ref.SHA256)
}

func (job ResearchJob) occurrenceID() string {
	if job.Request.FollowUpObservation != nil {
		return job.followUpID()
	}
	if job.Request.StrategyProfile == portfolioStrategy {
		key := fmt.Sprintf("tradingbot/jupiter-portfolio-research/v1/%s/%s", job.Owner, job.Slot.UTC().Format(time.RFC3339Nano))
		return researchUUID(sha256.Sum256([]byte(key)))
	}
	selected, ok := job.executionBinding()
	if !ok {
		return ""
	}
	key := fmt.Sprintf("tradingbot/live-nvdax-research-occurrence/v1/%s/%s/%s",
		job.Owner, selected.SecurityID, job.Slot.UTC().Format(time.RFC3339Nano))
	return researchUUID(sha256.Sum256([]byte(key)))
}

func (job ResearchJob) validTradeScope() bool {
	if job.Request.StrategyProfile == researchStrategy {
		return len(job.TradableMints) == 0
	}
	if job.Request.StrategyProfile != portfolioStrategy || len(job.TradableMints) != len(job.Request.Bindings) {
		return false
	}
	for i, mint := range job.TradableMints {
		if mint == "" {
			if job.Request.Bindings[i].Symbol == job.ExecutionSymbol {
				return false
			}
			continue
		}
		if !solana_balance.IsXStockMint(mint) || slices.Contains(job.TradableMints[:i], mint) ||
			strings.TrimSuffix(solana_balance.XStockSymbol(mint), "x") != job.Request.Bindings[i].Symbol {
			return false
		}
	}
	return true
}

func (job ResearchJob) mintForSymbol(symbol string) string {
	for i, binding := range job.Request.Bindings {
		if binding.Symbol == symbol && i < len(job.TradableMints) {
			return job.TradableMints[i]
		}
	}
	return ""
}

func (job ResearchJob) snapshotID() string {
	job.BindingSHA256 = ""
	job.Request.Portfolio.ID = ""
	encoded, err := json.Marshal(job)
	if err != nil {
		return ""
	}
	return researchUUID(sha256.Sum256(append([]byte("tradingbot/live-nvdax-research-snapshot/v1:"), encoded...)))
}

func (job ResearchJob) bindingSHA() string {
	job.BindingSHA256 = ""
	encoded, err := json.Marshal(job)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(append([]byte("tradingbot/live-nvdax-research-binding/v1:"), encoded...)))
}

func researchUUID(digest [32]byte) string {
	digest[6] = (digest[6] & 15) | 0x80
	digest[8] = (digest[8] & 63) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16])
}

func parseResearchAmount(text string) (*big.Rat, bool) {
	if !researchWireDecimal.MatchString(text) {
		return nil, false
	}
	return new(big.Rat).SetString(text)
}

func parseResearchPrice(text string) (*big.Rat, bool) {
	if !researchPriceDecimal.MatchString(text) {
		return nil, false
	}
	price, ok := new(big.Rat).SetString(text)
	return price, ok && price.Sign() > 0
}

func researchRawUnits(raw uint64, scale int) *big.Rat {
	return new(big.Rat).SetFrac(new(big.Int).SetUint64(raw), researchPowerTen(scale))
}

func researchPowerTen(scale int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(scale)), nil)
}

func researchFloorRaw(value *big.Rat, scale int) *big.Int {
	return new(big.Int).Quo(new(big.Int).Mul(value.Num(), researchPowerTen(scale)), value.Denom())
}

func formatResearchDecimal(value *big.Rat, scale int) string {
	exact := new(big.Rat).SetFrac(researchFloorRaw(value, scale), researchPowerTen(scale))
	text := exact.FloatString(scale)
	if scale > 0 {
		text = strings.TrimRight(strings.TrimRight(text, "0"), ".")
	}
	return text
}

func researchRepresentableMark(quantity, mark *big.Rat) string {
	const precision = 8
	for scale := precision; scale >= 0; scale-- {
		candidate := formatResearchDecimal(mark, scale)
		value, ok := parseResearchAmount(candidate)
		if !ok || value.Sign() <= 0 {
			continue
		}
		holdingValue := new(big.Rat).Mul(value, quantity)
		scaled := new(big.Rat).Mul(holdingValue, new(big.Rat).SetInt(researchPowerTen(precision)))
		if scaled.IsInt() && researchWireDecimal.MatchString(formatResearchDecimal(holdingValue, precision)) {
			return candidate
		}
	}
	return ""
}

func earlierResearchTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
