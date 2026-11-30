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
	"time"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const ownerPolicyDomain = "TradingBot Jupiter Owner Policy v1\n"
const routeProfileDomain = "TradingBot Jupiter Route Profile v1\n"

type OwnerPolicyDocument struct {
	SchemaVersion string        `json:"schema_version"`
	Owner         string        `json:"owner"`
	ExpiresAt     time.Time     `json:"expires_at"`
	Routes        []RouteLimits `json:"routes"`
}

// RouteLimits caps an exact account profile and constrains raw output/input.
// The ratio refers to raw units of the two mints in the pinned profile.
type RouteLimits struct {
	ProfileSHA256            string `json:"profile_sha256"`
	MaximumInputAmount       string `json:"maximum_input_amount"`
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
}

func OwnerPolicyMessage(canonical []byte) []byte {
	return append([]byte(ownerPolicyDomain), canonical...)
}

// VerifyOwnerPolicy authenticates the canonical Go JSON before the signer can
// accept any reservation claiming the resulting policy hash.
func VerifyOwnerPolicy(canonical, signature []byte, authority ed25519.PublicKey, now time.Time) (OwnerPolicy, error) {
	const maxPolicyBytes = 16 << 10
	const maxRoutes = 32
	if len(canonical) == 0 || len(canonical) > maxPolicyBytes || now.IsZero() {
		return OwnerPolicy{}, errors.New("invalid Jupiter owner policy size or clock")
	}
	key, err := jupiter_execution.DecodeApprovalPublicKey(base64.StdEncoding.EncodeToString(authority))
	wire := OwnerPolicyMessage(canonical)
	if err != nil || !ed25519.Verify(key, wire, signature) {
		return OwnerPolicy{}, errors.New("Jupiter owner policy signature is invalid")
	}
	var document OwnerPolicyDocument
	if json.Unmarshal(canonical, &document) != nil || document.SchemaVersion != "1" ||
		!solana_balance.ValidAddress(document.Owner) || !now.Before(document.ExpiresAt) ||
		len(document.Routes) == 0 || len(document.Routes) > maxRoutes {
		return OwnerPolicy{}, errors.New("invalid Jupiter owner policy document")
	}
	reencoded, err := json.Marshal(document)
	if err != nil || !bytes.Equal(reencoded, canonical) {
		return OwnerPolicy{}, errors.New("Jupiter owner policy is not canonical")
	}
	routes := make(map[string]RouteLimits, len(document.Routes))
	for _, route := range document.Routes {
		profile, err := hex.DecodeString(route.ProfileSHA256)
		_, input := quotes.PositiveAmount(route.MaximumInputAmount)
		_, numerator := quotes.PositiveAmount(route.MinimumOutputNumerator)
		_, denominator := quotes.PositiveAmount(route.MinimumOutputDenominator)
		_, fee := quotes.PositiveAmount(route.MaximumFeeLamports)
		_, exists := routes[route.ProfileSHA256]
		if err != nil || len(profile) != sha256.Size || hex.EncodeToString(profile) != route.ProfileSHA256 ||
			exists || !input || !numerator || !denominator || !fee || route.MaximumSlippageBPS > 10_000 {
			return OwnerPolicy{}, errors.New("invalid limits or duplicate route in Jupiter owner policy")
		}
		routes[route.ProfileSHA256] = route
	}
	hash := sha256.Sum256(wire)
	return OwnerPolicy{
		owner: document.Owner, authority: slices.Clone(key), expiresAt: document.ExpiresAt,
		hash: hex.EncodeToString(hash[:]), routes: routes,
	}, nil
}

func (policy OwnerPolicy) SHA256() string { return policy.hash }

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
	if !validInput || !validOutput || !validFee || input > maxInput || fee > maxFee {
		return false
	}
	gotHi, gotLo := bits.Mul64(output, denominator)
	wantHi, wantLo := bits.Mul64(input, numerator)
	return gotHi > wantHi || (gotHi == wantHi && gotLo >= wantLo)
}
