package jupiter_verify

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math"
	"slices"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	nvdaCLMMBaseFeeLamports = 5_000 // One signature: https://solana.com/developers/docs/core/fees
	nvdaCLMMBasisPoints     = 10_000
	nvdaCLMMRouteDataLength = 35
)

// Account and instruction order reproduced from finalized slot 475899839.
// The pool and three tick arrays are intentionally pinned to one observed
// Raydium CLMM layout. This is a structural research check with no signing path.
// https://github.com/jup-ag/instruction-parser/blob/main/src/idl/jupiter.ts
// https://github.com/raydium-io/raydium-clmm/blob/master/programs/amm/src/instructions/swap_v2.rs
var (
	nvdaCLMMProgram = solana.MustPublicKeyFromBase58("CAMMCzo5YL8w4VFF8KVHrK22GGUsp5VTaW7grrKgrWqK")
	nvdaCLMMMint    = solana.MustPublicKeyFromBase58(solana_balance.XStockNVDAMint)
	nvdaCLMMUSDC    = solana.MustPublicKeyFromBase58(nativeUSDC)
	nvdaCLMMTable   = solana.MustPublicKeyFromBase58("GQqGAHmgcyP6UE5LPJZi1C3vfPKr8izRsH5YUPMSfWi7")
	nvdaCLMMTicks   = [...]solana.PublicKey{
		solana.MustPublicKeyFromBase58("EuBchY91eh6kfQnN7f37EmAcjnufUJ3sduTmDGzYJJdq"),
		solana.MustPublicKeyFromBase58("3Cyzapi5APrMb694piGvTiah5Kfn3ADcbf1p4jM7KN9j"),
		solana.MustPublicKeyFromBase58("6qAmaQgdv99N3VfDRCEUNASwgMiRv7mXANfjsJzgM7Gh"),
	}
	nvdaCLMMWritable = [...]solana.PublicKey{
		solana.MustPublicKeyFromBase58("49iMatQtoyabsYAQc8GafVq6aeBFVDxSRH44oiatyyw6"), // pool
		solana.MustPublicKeyFromBase58("4JEtq7NraU9U5URcCKSv6sWRRgDSuSnUjYDqpSJSWohY"), // input vault
		solana.MustPublicKeyFromBase58("4iGbEJNTpdZAUAF8N23w4zXBe1wsq3V3sjRXzMv5EkF6"), // bitmap extension
		solana.MustPublicKeyFromBase58("BhVGr6ZSa3kDc2d1XHXHTfoGQos8RbeDTjJfBaXMoLQH"), // observation
		solana.MustPublicKeyFromBase58("DyKsypuzQvhi37K8UvjCMBC43h4HtW4r6jhWoqHyrSSe"), // output vault
	}
	nvdaCLMMReadonly = [...]solana.PublicKey{
		solana.MemoProgramID, solana.TokenProgramID, solana.Token2022ProgramID, nvdaCLMMMint, nvdaCLMMProgram,
		solana.MustPublicKeyFromBase58("DrdecJVzkaRsf1TQu1g7iFncaokikVTHqpzPjenjRySY"), // AMM configuration
		nvdaCLMMUSDC,
	}
	nvdaCLMMWritableIndices = [...]uint8{179, 185, 182, 184, 188}
	nvdaCLMMReadonlyIndices = [...]uint8{15, 0, 156, 192, 187, 190, 19}
	nvdaCLMMRoutePrefix     = [...]byte{
		229, 23, 203, 151, 122, 227, 173, 42, // Anchor global:route
		1, 0, 0, 0, // A single Borsh RoutePlanStep
		40, 100, 0, 1, // RaydiumClmmV2, 100%, input index 0, output index 1
	}
	nvdaCLMMRouteAccounts = [...]uint16{
		16, 0, 4, 3, 7, 17, 7, 8, 7, // Jupiter Route accounts (optional accounts use JUP6)
		18, 0, 19, 9, 4, 3, 10, 13, 12, 15, 16, 14, 20, 17, 11, 5, 1, 2, // Raydium CPI
		7, // trailing Jupiter program account
	}
)

// NVDAxCLMMPolicy is independent of the candidate. LookupContextSlot pins the
// exact finalized lookup observation the caller authorized for inspection.
type NVDAxCLMMPolicy struct {
	Owner                   solana.PublicKey
	LookupContextSlot       uint64
	InputAmount             uint64
	MinimumOutputAmount     uint64
	MaximumSlippageBPS      uint16
	ComputeBudgetCaps       ComputeBudgetCaps
	MaximumTotalFeeLamports uint64
}

// NVDAxCLMMRoute describes an observed layout, with raw token amounts and
// fee amounts denominated in lamports. MinimumOutputAmount is a conservative
// floor derived from the route quote and slippage.
type NVDAxCLMMRoute struct {
	InputAccount        solana.PublicKey
	OutputAccount       solana.PublicKey
	InputAmount         uint64
	QuotedOutputAmount  uint64
	MinimumOutputAmount uint64
	SlippageBPS         uint16
	ComputeBudget       ComputeBudget
	TotalFeeLamports    uint64
}

// InspectNVDAxCLMMRoute accepts the one demonstrated USDC-to-NVDAx v0 Route
// layout with existing ATAs and zero platform fee. The typed observation must
// come from the trusted lookup-table reader. Mint, pool, and account state and
// blockhash lifetime require separate checks before any authorization.
func InspectNVDAxCLMMRoute(message solana.Message, resolved solana_balance.LookupTableResolution, policy NVDAxCLMMPolicy) (NVDAxCLMMRoute, error) {
	if message.GetVersion() != solana.MessageVersionV0 || message.IsResolved() || message.Sanitize() != nil ||
		message.RecentBlockhash == (solana.Hash{}) ||
		message.Header != (solana.MessageHeader{NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: 3}) ||
		len(message.Instructions) != 3 || !policy.Owner.IsOnCurve() || policy.Owner.IsZero() {
		return NVDAxCLMMRoute{}, errors.New("unsupported NVDAx version, signer or instruction envelope")
	}
	input, _, err := solana.FindAssociatedTokenAddressWithProgram(policy.Owner, nvdaCLMMUSDC, solana.TokenProgramID)
	if err != nil {
		return NVDAxCLMMRoute{}, errors.New("cannot derive the native USDC account")
	}
	output, _, err := solana.FindAssociatedTokenAddressWithProgram(policy.Owner, nvdaCLMMMint, solana.Token2022ProgramID)
	if err != nil {
		return NVDAxCLMMRoute{}, errors.New("cannot derive the NVDAx Token-2022 account")
	}
	expectedStatic := solana.PublicKeySlice{
		policy.Owner, nvdaCLMMTicks[1], nvdaCLMMTicks[2], output, input, nvdaCLMMTicks[0],
		solana.ComputeBudget, jupiterProgram, eventAuthority,
	}
	if !slices.Equal(message.AccountKeys, expectedStatic) ||
		!matchesNVDAxCLMMLookup(message, resolved, policy.LookupContextSlot) {
		return NVDAxCLMMRoute{}, errors.New("NVDAx message uses unapproved account keys, lookup indices or roles")
	}

	route := message.Instructions[2]
	if route.ProgramIDIndex != 7 || !slices.Equal(route.Accounts, nvdaCLMMRouteAccounts[:]) ||
		len(route.Data) != nvdaCLMMRouteDataLength ||
		!bytes.Equal(route.Data[:len(nvdaCLMMRoutePrefix)], nvdaCLMMRoutePrefix[:]) || route.Data[34] != 0 {
		return NVDAxCLMMRoute{}, errors.New("expected only a single legacy Raydium CLMM exact-in leg without platform fee")
	}
	in := binary.LittleEndian.Uint64(route.Data[16:24])
	quoted := binary.LittleEndian.Uint64(route.Data[24:32])
	slippage := binary.LittleEndian.Uint16(route.Data[32:34])
	if in == 0 || in != policy.InputAmount || quoted == 0 || policy.MinimumOutputAmount == 0 ||
		policy.MaximumSlippageBPS > nvdaCLMMBasisPoints || slippage > policy.MaximumSlippageBPS {
		return NVDAxCLMMRoute{}, errors.New("NVDAx exact input, quote or slippage outside trusted policy")
	}
	scale := nvdaCLMMBasisPoints - uint64(slippage)
	floor := (quoted/nvdaCLMMBasisPoints)*scale + (quoted%nvdaCLMMBasisPoints)*scale/nvdaCLMMBasisPoints
	if floor < policy.MinimumOutputAmount {
		return NVDAxCLMMRoute{}, errors.New("NVDAx minimum output below trusted policy")
	}
	budget, err := EvaluateComputeBudget(message, policy.ComputeBudgetCaps)
	if err != nil {
		return NVDAxCLMMRoute{}, err
	}
	if budget.PriorityFeeLamports > math.MaxUint64-nvdaCLMMBaseFeeLamports ||
		budget.PriorityFeeLamports+nvdaCLMMBaseFeeLamports > policy.MaximumTotalFeeLamports {
		return NVDAxCLMMRoute{}, errors.New("NVDAx total transaction fee outside trusted cap")
	}
	return NVDAxCLMMRoute{
		InputAccount: input, OutputAccount: output, InputAmount: in, QuotedOutputAmount: quoted,
		MinimumOutputAmount: floor, SlippageBPS: slippage, ComputeBudget: budget,
		TotalFeeLamports: budget.PriorityFeeLamports + nvdaCLMMBaseFeeLamports,
	}, nil
}

func matchesNVDAxCLMMLookup(message solana.Message, resolved solana_balance.LookupTableResolution, trustedSlot uint64) bool {
	if trustedSlot == 0 || resolved.ContextSlot != trustedSlot || len(message.AddressTableLookups) != 1 {
		return false
	}
	lookup := message.AddressTableLookups[0]
	if lookup.AccountKey != nvdaCLMMTable ||
		!slices.Equal(lookup.WritableIndexes, nvdaCLMMWritableIndices[:]) ||
		!slices.Equal(lookup.ReadonlyIndexes, nvdaCLMMReadonlyIndices[:]) ||
		!slices.Equal(resolved.Writable, nvdaCLMMWritable[:]) || !slices.Equal(resolved.Readonly, nvdaCLMMReadonly[:]) {
		return false
	}
	seen := make(map[solana.PublicKey]bool, len(message.AccountKeys)+len(resolved.Writable)+len(resolved.Readonly))
	for _, list := range []solana.PublicKeySlice{message.AccountKeys, resolved.Writable, resolved.Readonly} {
		for _, address := range list {
			if seen[address] {
				return false
			}
			seen[address] = true
		}
	}
	return true
}
