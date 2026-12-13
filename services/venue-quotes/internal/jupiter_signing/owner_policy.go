package jupiter_signing

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/bits"
	"slices"
	"strconv"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const ownerPolicyDomain = "TradingBot Jupiter Owner Policy v1\n"
const routeProfileDomain = "TradingBot Jupiter Route Profile v1\n"

type OwnerPolicyDocument struct {
	SchemaVersion    string            `json:"schema_version"`
	Owner            string            `json:"owner"`
	ExpiresAt        time.Time         `json:"expires_at"`
	Routes           []RouteLimits     `json:"routes"`
	AllowAutomation  bool              `json:"allow_automation,omitempty"`
	AutomationBudget *AutomationBudget `json:"automation_budget,omitempty"`
}

// RouteLimits constrains an exact account profile and raw output/input.
// The ratio refers to raw units of the two mints in the pinned profile.
type RouteLimits struct {
	ProfileSHA256            string `json:"profile_sha256"`
	MaximumInputAmount       string `json:"maximum_input_amount,omitempty"`
	MinimumOutputNumerator   string `json:"minimum_output_numerator"`
	MinimumOutputDenominator string `json:"minimum_output_denominator"`
	MaximumFeeLamports       string `json:"maximum_fee_lamports"`
	MaximumSlippageBPS       uint16 `json:"maximum_slippage_bps"`
}

// OwnerPolicy is immutable, verified policy material loaded on the signer.
type OwnerPolicy struct {
	owner     string
	authority ed25519.PublicKey
	expiresAt time.Time
	hash      string
	routes    map[string]RouteLimits
	automatic bool
	budget    AutomationBudget
}

func OwnerPolicyMessage(canonical []byte) []byte {
	return append([]byte(ownerPolicyDomain), canonical...)
}

// VerifyOwnerPolicy authenticates the canonical Go JSON before the signer can
// accept any reservation claiming the resulting policy hash.
func VerifyOwnerPolicy(canonical, signature []byte, authority ed25519.PublicKey, now time.Time) (OwnerPolicy, error) {
	const maxPolicyBytes = 16 << 10
	if len(canonical) == 0 || len(canonical) > maxPolicyBytes || now.IsZero() {
		return OwnerPolicy{}, errors.New("invalid Jupiter owner policy size or clock")
	}
	key, err := jupiter_execution.DecodeApprovalPublicKey(base64.StdEncoding.EncodeToString(authority))
	wire := OwnerPolicyMessage(canonical)
	if err != nil || !ed25519.Verify(key, wire, signature) {
		return OwnerPolicy{}, errors.New("Jupiter owner policy signature is invalid")
	}
	var document OwnerPolicyDocument
	if json.Unmarshal(canonical, &document) != nil {
		return OwnerPolicy{}, errors.New("invalid Jupiter owner policy document")
	}
	if err := ValidateOwnerPolicyDocument(document, now); err != nil {
		return OwnerPolicy{}, err
	}
	reencoded, err := json.Marshal(document)
	if err != nil || !bytes.Equal(reencoded, canonical) {
		return OwnerPolicy{}, errors.New("Jupiter owner policy is not canonical")
	}
	routes := make(map[string]RouteLimits, len(document.Routes))
	for _, route := range document.Routes {
		routes[route.ProfileSHA256] = route
	}
	var budget AutomationBudget
	if document.AutomationBudget != nil {
		budget = *document.AutomationBudget
	} else if document.SchemaVersion == "5" {
		budget.WalletBalanceOnly = true
	}
	hash := sha256.Sum256(wire)
	return OwnerPolicy{
		owner: document.Owner, authority: slices.Clone(key), expiresAt: document.ExpiresAt, budget: budget,
		hash: hex.EncodeToString(hash[:]), routes: routes, automatic: document.AllowAutomation,
	}, nil
}

// ValidateOwnerPolicyDocument checks the terms before an owner signs or a
// verifier accepts the canonical serialization.
func ValidateOwnerPolicyDocument(document OwnerPolicyDocument, now time.Time) error {
	maxRoutes := 32
	budgetedVersion := document.SchemaVersion == "3" || document.SchemaVersion == "4"
	walletVersion := document.SchemaVersion == "5"
	if budgetedVersion {
		maxRoutes = 46
	}
	if walletVersion {
		maxRoutes = 2 * solana_balance.MaxXStockPortfolio
	}
	validVersion := (document.SchemaVersion == "1" && !document.AllowAutomation && document.AutomationBudget == nil) ||
		(document.SchemaVersion == "2" && document.AllowAutomation && document.AutomationBudget == nil) ||
		(walletVersion && document.AutomationBudget == nil) ||
		(budgetedVersion && document.AllowAutomation && document.AutomationBudget != nil && document.AutomationBudget.valid() &&
			document.AutomationBudget.UnlimitedTrades == (document.SchemaVersion == "4"))
	if !validVersion || !solana_balance.ValidAddress(document.Owner) || now.IsZero() || !now.Before(document.ExpiresAt) ||
		len(document.Routes) == 0 || len(document.Routes) > maxRoutes {
		return errors.New("invalid Jupiter owner policy document")
	}
	seen := make(map[string]struct{}, len(document.Routes))
	for _, route := range document.Routes {
		profile, err := hex.DecodeString(route.ProfileSHA256)
		_, input := quotes.PositiveAmount(route.MaximumInputAmount)
		if walletVersion {
			input = route.MaximumInputAmount == ""
		}
		_, numerator := quotes.PositiveAmount(route.MinimumOutputNumerator)
		_, denominator := quotes.PositiveAmount(route.MinimumOutputDenominator)
		_, fee := quotes.PositiveAmount(route.MaximumFeeLamports)
		_, exists := seen[route.ProfileSHA256]
		if err != nil || len(profile) != sha256.Size || hex.EncodeToString(profile) != route.ProfileSHA256 ||
			exists || !input || !numerator || !denominator || !fee || route.MaximumSlippageBPS > 10_000 {
			return errors.New("invalid limits or duplicate route in Jupiter owner policy")
		}
		seen[route.ProfileSHA256] = struct{}{}
	}
	return nil
}

func (policy OwnerPolicy) SHA256() string { return policy.hash }

// Owner is the wallet approved by the verified policy.
func (policy OwnerPolicy) Owner() string { return policy.owner }

// AllowsAutomation requires an authenticated, unexpired automation policy.
func (policy OwnerPolicy) AllowsAutomation() bool {
	return policy.automatic && time.Now().Before(policy.expiresAt) &&
		(policy.budget.WalletBalanceOnly || policy.budget.MaximumTrades > 0 || policy.budget.UnlimitedTrades)
}

// AllowsAutomationRoute checks the configured profile and fee ceilings before
// the scheduler requests research or attempts a reservation.
func (policy OwnerPolicy) AllowsAutomationRoute(route jupiter_verify.RoutePolicy) bool {
	if !policy.AllowsAutomation() || route.Owner != policy.owner {
		return false
	}
	profile, err := RouteProfileSHA256(route)
	limits, supported := policy.routes[profile]
	fee, validFee := quotes.PositiveAmount(route.MaximumFeeLamports)
	maxFee, _ := quotes.PositiveAmount(limits.MaximumFeeLamports)
	if err != nil || !supported || !validFee || fee > maxFee || route.MaximumSlippageBPS > limits.MaximumSlippageBPS {
		return false
	}
	if policy.budget.WalletBalanceOnly {
		return true
	}
	totalFee, _ := quotes.PositiveAmount(policy.budget.MaximumTotalFeeLamports)
	_, budgetedInput := policy.budget.MaximumInputAmountByMint[route.InputMint]
	return budgetedInput && fee <= totalFee
}

// MinimumOutputFor derives the smallest permitted raw output for an exact-in
// amount from the signed ratio. It makes no assumption about a provider quote.
func (policy OwnerPolicy) MinimumOutputFor(route jupiter_verify.RoutePolicy, rawInput string, now time.Time) (string, error) {
	profile, err := RouteProfileSHA256(route)
	limits, supported := policy.routes[profile]
	input, valid := quotes.PositiveAmount(rawInput)
	if err != nil || !supported || !valid {
		return "", ErrReservation
	}
	numerator, _ := quotes.PositiveAmount(limits.MinimumOutputNumerator)
	denominator, _ := quotes.PositiveAmount(limits.MinimumOutputDenominator)
	high, low := bits.Mul64(input, numerator)
	if high >= denominator {
		return "", ErrReservation
	}
	floor, remainder := bits.Div64(high, low, denominator)
	if remainder != 0 {
		if floor == ^uint64(0) {
			return "", ErrReservation
		}
		floor++
	}
	route.InputAmount, route.MinimumOutputAmount = rawInput, strconv.FormatUint(floor, 10)
	if !policy.allows(route, now) {
		return "", ErrReservation
	}
	return route.MinimumOutputAmount, nil
}

// RouteProfileSHA256 fingerprints the structural terms. Economic limits and
// expiry are checked independently against the signed owner document.
func RouteProfileSHA256(route jupiter_verify.RoutePolicy) (string, error) {
	route.InputAmount, route.MinimumOutputAmount, route.MaximumFeeLamports = "", "", ""
	route.ExpiresAt, route.MaximumSlippageBPS = time.Time{}, 0
	payload, err := json.Marshal(route)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(append([]byte(routeProfileDomain), payload...))
	return hex.EncodeToString(hash[:]), nil
}

func (policy OwnerPolicy) allows(route jupiter_verify.RoutePolicy, now time.Time) bool {
	if route.Owner != policy.owner || !now.Before(route.ExpiresAt) || route.ExpiresAt.After(policy.expiresAt) {
		return false
	}
	profile, err := RouteProfileSHA256(route)
	limits, supported := policy.routes[profile]
	if err != nil || !supported || route.MaximumSlippageBPS > limits.MaximumSlippageBPS {
		return false
	}
	input, validInput := quotes.PositiveAmount(route.InputAmount)
	output, validOutput := quotes.PositiveAmount(route.MinimumOutputAmount)
	fee, validFee := quotes.PositiveAmount(route.MaximumFeeLamports)
	maxInput, _ := quotes.PositiveAmount(limits.MaximumInputAmount)
	maxFee, _ := quotes.PositiveAmount(limits.MaximumFeeLamports)
	numerator, _ := quotes.PositiveAmount(limits.MinimumOutputNumerator)
	denominator, _ := quotes.PositiveAmount(limits.MinimumOutputDenominator)
	if !validInput || !validOutput || !validFee || fee > maxFee || (!policy.budget.WalletBalanceOnly && input > maxInput) {
		return false
	}
	gotHi, gotLo := bits.Mul64(output, denominator)
	wantHi, wantLo := bits.Mul64(input, numerator)
	return gotHi > wantHi || (gotHi == wantHi && gotLo >= wantLo)
}
