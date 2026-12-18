package jupiter_verify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

// NVDAxCLMMProfile pins a direct xStock pool, account layout, Token-2022 mint
// configuration and compute ceilings. Its original wire name is retained.
type NVDAxCLMMProfile struct {
	// The zero value means legacy Route and preserves existing signed hashes.
	RouteInstructionFormat string                                   `json:"route_instruction_format,omitempty"`
	MessageLayoutSHA256    string                                   `json:"message_layout_sha256"`
	MintDataSHA256         string                                   `json:"mint_data_sha256"`
	MintDataHashMode       string                                   `json:"mint_data_hash_mode,omitempty"`
	LoadedAddresses        solana_balance.SettlementLoadedAddresses `json:"loaded_addresses"`
	ComputeBudgetCaps      ComputeBudgetCaps                        `json:"compute_budget_caps"`
	Pool                   string                                   `json:"pool,omitempty"`
	Venue                  jupiter.BuildVenue                       `json:"venue,omitempty"`
}

// NVDAxRouteV2Format explicitly opts a signed CLMM profile into RouteV2.
const NVDAxRouteV2Format = "route_v2"

var ErrXStockMintStateChanged = errors.New("xStock mint permissions or transfers differ from the authorized state")

const (
	nvdaCLMMBaseFeeLamports = 5_000 // One signature: https://solana.com/developers/docs/core/fees
	nvdaCLMMRouteDataLength = 35
)

var (
	nvdaCLMMProgram = solana.MustPublicKeyFromBase58("CAMMCzo5YL8w4VFF8KVHrK22GGUsp5VTaW7grrKgrWqK")
	nvdaCLMMUSDC    = solana.MustPublicKeyFromBase58(nativeUSDC)

	// Legacy signed profiles omit the pool and use this fixed observation.
	nvdaCLMMTable = solana.MustPublicKeyFromBase58("GQqGAHmgcyP6UE5LPJZi1C3vfPKr8izRsH5YUPMSfWi7")
	nvdaCLMMPool  = solana_balance.RaydiumCLMMPool{
		Pool:        solana.MustPublicKeyFromBase58("49iMatQtoyabsYAQc8GafVq6aeBFVDxSRH44oiatyyw6"),
		Config:      solana.MustPublicKeyFromBase58("DrdecJVzkaRsf1TQu1g7iFncaokikVTHqpzPjenjRySY"),
		USDVault:    solana.MustPublicKeyFromBase58("4JEtq7NraU9U5URcCKSv6sWRRgDSuSnUjYDqpSJSWohY"),
		XStockVault: solana.MustPublicKeyFromBase58("DyKsypuzQvhi37K8UvjCMBC43h4HtW4r6jhWoqHyrSSe"),
		Observation: solana.MustPublicKeyFromBase58("BhVGr6ZSa3kDc2d1XHXHTfoGQos8RbeDTjJfBaXMoLQH"),
		Bitmap:      solana.MustPublicKeyFromBase58("4iGbEJNTpdZAUAF8N23w4zXBe1wsq3V3sjRXzMv5EkF6"),
	}
	nvdaCLMMRoutePrefix = [...]byte{
		229, 23, 203, 151, 122, 227, 173, 42, // Anchor global:route
		1, 0, 0, 0, // A single Borsh RoutePlanStep
		40, 100, 0, 1, // RaydiumClmmV2, 100%, input index 0, output index 1
	}
)

type xStockSigningChain interface {
	SigningPreflight
	ResolveLookupTables(context.Context, solana.Message) (solana_balance.LookupTableResolution, error)
	XStockTransferPolicy(context.Context, string) (solana_balance.XStockTransferPolicy, error)
}

// NVDAxMessageLayoutSHA256 excludes only the recent blockhash and instruction
// payloads. Economic arguments and discriminators are checked separately.
func NVDAxMessageLayoutSHA256(message solana.Message) (string, error) {
	if message.GetVersion() != solana.MessageVersionV0 || message.IsResolved() || message.Sanitize() != nil {
		return "", errors.New("invalid unresolved Jupiter v0 message")
	}
	message.RecentBlockhash = solana.Hash{}
	message.Instructions = slices.Clone(message.Instructions)
	for i := range message.Instructions {
		message.Instructions[i].Data = nil
	}
	wire, err := message.MarshalBinary()
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(wire)
	return hex.EncodeToString(digest[:]), nil
}

func verifyXStockForSigning(ctx context.Context, chain xStockSigningChain, prepared jupiter.PreparedSwap, policy RoutePolicy, now time.Time) (VerifiedSwap, error) {
	inputAmount, quoted, floor, err := verifyTerms(prepared, policy, now)
	if err != nil {
		return VerifiedSwap{}, err
	}
	if !solana_balance.IsXStockMint(prepared.AssetMint) ||
		!((prepared.Side == "BUY" && policy.OutputDecimals == 8) || (prepared.Side == "SELL" && policy.InputDecimals == 8)) {
		return VerifiedSwap{}, errors.New("only a registered xStock and native USDC CLMM pair is supported")
	}
	tx, raw, err := decodeUnsignedV0(prepared.TransactionBase64, true)
	if err != nil {
		return VerifiedSwap{}, err
	}
	message := tx.Message
	profile := policy.NVDAxCLMM
	if !profile.Venue.Supported() || (profile.Venue != "" && profile.RouteInstructionFormat != NVDAxRouteV2Format) {
		return VerifiedSwap{}, errors.New("unsupported signed xStock venue or swap format")
	}
	layout, err := NVDAxMessageLayoutSHA256(message)
	if err != nil || layout != profile.MessageLayoutSHA256 ||
		message.Header.NumRequiredSignatures != 1 || message.Header.NumReadonlySignedAccounts != 0 ||
		message.Header.NumReadonlyUnsignedAccounts != policy.ReadonlyUnsignedAccounts ||
		len(message.AddressTableLookups) != 1 ||
		(policy.ExecutionTransport == "" && message.AddressTableLookups[0].AccountKey != nvdaCLMMTable) ||
		!samePublicKeys(message.AccountKeys, policy.AccountKeys) || message.AccountKeys[0].String() != policy.Owner {
		return VerifiedSwap{}, errors.New("xStock message differs from the authorized account layout")
	}
	if len(message.Instructions) != 3 {
		return VerifiedSwap{}, errors.New("unexpected instructions in xStock transaction")
	}
	budget, err := EvaluateComputeBudget(message, profile.ComputeBudgetCaps)
	maxFee, _ := quotes.PositiveAmount(policy.MaximumFeeLamports)
	if errors.Is(err, ErrExecutionFeeLimit) || maxFee < nvdaCLMMBaseFeeLamports ||
		err == nil && budget.PriorityFeeLamports > maxFee-nvdaCLMMBaseFeeLamports {
		return VerifiedSwap{}, ErrExecutionFeeLimit
	}
	if err != nil ||
		prepared.SignatureFeeLamports != strconv.Itoa(nvdaCLMMBaseFeeLamports) ||
		prepared.PriorityFeeLamports != strconv.FormatUint(budget.PriorityFeeLamports, 10) {
		return VerifiedSwap{}, errors.New("xStock compute and base fees differ from the authorized quote")
	}
	route := message.Instructions[2]
	var direction, instructionOK bool
	if profile.RouteInstructionFormat == NVDAxRouteV2Format {
		direction, instructionOK = jupiter.MatchExactInRouteV2(route.Data, profile.Venue, inputAmount, quoted, prepared.SlippageBPS)
	} else if profile.RouteInstructionFormat == "" {
		instructionOK = matchesLegacyNVDAxInstruction(route.Data, inputAmount, quoted, prepared.SlippageBPS)
	}
	if !instructionOK || int(route.ProgramIDIndex) >= len(message.AccountKeys) || message.AccountKeys[route.ProgramIDIndex] != jupiterProgram ||
		!slices.Equal(route.Accounts, policy.InstructionAccounts) {
		return VerifiedSwap{}, errors.New("xStock instruction differs from its approved swap and amounts")
	}
	resolved, err := chain.ResolveLookupTables(ctx, message)
	if err != nil {
		return VerifiedSwap{}, err
	}
	if !samePublicKeys(resolved.Writable, profile.LoadedAddresses.Writable) ||
		!samePublicKeys(resolved.Readonly, profile.LoadedAddresses.Readonly) {
		return VerifiedSwap{}, errors.New("xStock lookup-table addresses changed")
	}
	var input, output solana.PublicKey
	switch profile.Venue {
	case jupiter.OrcaWhirlpoolVenue:
		input, output, err = checkOrcaWhirlpoolAccounts(ctx, chain, message, resolved, policy, prepared.AssetMint, direction)
	default:
		pool, poolErr := xStockCLMMPool(ctx, chain, prepared.AssetMint, policy)
		if poolErr != nil {
			return VerifiedSwap{}, poolErr
		}
		input, output, err = checkXStockCLMMAccounts(message, resolved, policy, prepared.Side, solana.MustPublicKeyFromBase58(prepared.AssetMint), pool)
	}
	if err != nil {
		return VerifiedSwap{}, err
	}
	mint, err := chain.XStockTransferPolicy(ctx, prepared.AssetMint)
	if err != nil {
		return VerifiedSwap{}, err
	}
	hash := mint.MintDataSHA256
	switch profile.MintDataHashMode {
	case "":
	case solana_balance.XStockTransferConfigV1:
		hash = mint.TransferConfigHash
	default:
		return VerifiedSwap{}, ErrXStockMintStateChanged
	}
	if hash == "" || hash != profile.MintDataSHA256 || mint.Permissions.Paused ||
		mint.Permissions.TransferHookProgram != nil || mint.Permissions.DefaultAccountState != "initialized" {
		return VerifiedSwap{}, ErrXStockMintStateChanged
	}
	return VerifiedSwap{
		unsigned: raw, owner: policy.Owner,
		settlement: solana_balance.SettlementExpectation{
			InputAccount: input.String(), InputMint: policy.InputMint, InputDecimals: policy.InputDecimals,
			OutputAccount: output.String(), OutputMint: policy.OutputMint, OutputDecimals: policy.OutputDecimals,
			InputAmount: policy.InputAmount, MinimumOutputAmount: strconv.FormatUint(floor, 10),
			MaximumFeeLamports: policy.MaximumFeeLamports,
			LoadedAddresses: &solana_balance.SettlementLoadedAddresses{
				Writable: slices.Clone(profile.LoadedAddresses.Writable), Readonly: slices.Clone(profile.LoadedAddresses.Readonly),
			},
		},
	}, nil
}

func matchesLegacyNVDAxInstruction(data []byte, input, quote uint64, slippage uint16) bool {
	return len(data) == nvdaCLMMRouteDataLength && bytes.Equal(data[:len(nvdaCLMMRoutePrefix)], nvdaCLMMRoutePrefix[:]) &&
		binary.LittleEndian.Uint64(data[16:24]) == input && binary.LittleEndian.Uint64(data[24:32]) == quote &&
		binary.LittleEndian.Uint16(data[32:34]) == slippage && data[34] == 0
}

func samePublicKeys(actual solana.PublicKeySlice, expected []string) bool {
	if len(actual) != len(expected) {
		return false
	}
	for i, key := range actual {
		if key.String() != expected[i] {
			return false
		}
	}
	return true
}

func xStockCLMMPool(ctx context.Context, chain xStockSigningChain, mint string, policy RoutePolicy) (solana_balance.RaydiumCLMMPool, error) {
	if policy.NVDAxCLMM.Pool == "" && mint == solana_balance.XStockNVDAMint {
		return nvdaCLMMPool, nil
	}
	reader, ok := chain.(interface {
		RaydiumCLMMPool(context.Context, string, string) (solana_balance.RaydiumCLMMPool, error)
	})
	if !ok || policy.NVDAxCLMM.Pool == "" || policy.ExecutionTransport != jupiter.SolanaRPCTransport {
		return solana_balance.RaydiumCLMMPool{}, errors.New("xStock signing requires a pinned direct Raydium pool")
	}
	return reader.RaydiumCLMMPool(ctx, policy.NVDAxCLMM.Pool, mint)
}

func checkXStockCLMMAccounts(message solana.Message, resolved solana_balance.LookupTableResolution, policy RoutePolicy, side string,
	stock solana.PublicKey, pool solana_balance.RaydiumCLMMPool,
) (solana.PublicKey, solana.PublicKey, error) {
	invalid := errors.New("unexpected xStock wallet, program, vault or tick account roles")
	inMint, outMint := nvdaCLMMUSDC, stock
	inProgram, outProgram := solana.TokenProgramID, solana.Token2022ProgramID
	inVault, outVault := pool.USDVault, pool.XStockVault
	if side == "SELL" {
		inMint, outMint = outMint, inMint
		inProgram, outProgram = outProgram, inProgram
		inVault, outVault = outVault, inVault
	}
	owner := message.AccountKeys[0]
	input, _, inErr := solana.FindAssociatedTokenAddressWithProgram(owner, inMint, inProgram)
	output, _, outErr := solana.FindAssociatedTokenAddressWithProgram(owner, outMint, outProgram)
	if inErr != nil || outErr != nil || !message.IsWritableStatic(input) || !message.IsWritableStatic(output) {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	type role struct {
		key      solana.PublicKey
		writable bool
	}
	// Legacy Jupiter Route roles. The fee and optional destination use the
	// Jupiter program as a sentinel.
	roles := []role{
		{solana.Token2022ProgramID, false}, {owner, true}, {input, true}, {output, true}, {jupiterProgram, false},
		{outMint, false}, {jupiterProgram, false}, {eventAuthority, false}, {jupiterProgram, false},
	}
	if policy.NVDAxCLMM != nil && policy.NVDAxCLMM.RouteInstructionFormat == NVDAxRouteV2Format {
		// RouteV2 names both mints and token programs. Require the optional
		// destination sentinel observed for the owner ATA route.
		roles = []role{
			{owner, true}, {input, true}, {output, true}, {inMint, false}, {outMint, false},
			{inProgram, false}, {outProgram, false}, {jupiterProgram, false}, {eventAuthority, false}, {jupiterProgram, false},
		}
	}
	// Both Jupiter methods use the same named Raydium SwapV2 CPI roles.
	roles = append(roles, []role{
		{nvdaCLMMProgram, false}, {owner, true}, {pool.Config, false}, {pool.Pool, true},
		{input, true}, {output, true}, {inVault, true}, {outVault, true}, {pool.Observation, true},
		{solana.TokenProgramID, false}, {solana.Token2022ProgramID, false}, {solana.MemoProgramID, false},
		{inMint, false}, {outMint, false},
	}...)
	indices := policy.InstructionAccounts
	if len(indices) < len(roles)+2 || len(indices) > len(roles)+5 {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	keys := slices.Concat(message.AccountKeys, resolved.Writable, resolved.Readonly)
	static := len(message.AccountKeys)
	writableStatic := static - int(message.Header.NumReadonlyUnsignedAccounts)
	match := func(index uint16, expected role) bool {
		i := int(index)
		if i >= len(keys) {
			return false
		}
		writable := i < writableStatic || (i >= static && i < static+len(resolved.Writable))
		return keys[i] == expected.key && writable == expected.writable
	}
	for i, expected := range roles {
		if !match(indices[i], expected) {
			return solana.PublicKey{}, solana.PublicKey{}, invalid
		}
	}
	if !match(indices[len(indices)-1], role{jupiterProgram, false}) {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	seen := make(map[solana.PublicKey]bool, len(roles))
	for _, expected := range roles {
		seen[expected.key] = true
	}
	seen[solana.ComputeBudget] = true
	ticks := 0
	for _, index := range indices[len(roles) : len(indices)-1] {
		i := int(index)
		if i >= len(keys) || seen[keys[i]] || !match(index, role{keys[i], true}) {
			return solana.PublicKey{}, solana.PublicKey{}, invalid
		}
		seen[keys[i]] = true
		if keys[i] != pool.Bitmap {
			ticks++
		}
	}
	if ticks == 0 || ticks > 3 || len(seen) != len(keys) {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	return input, output, nil
}
