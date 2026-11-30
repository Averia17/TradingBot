package jupiter_verify

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"

	solana "github.com/solana-foundation/solana-go/v2"
)

// Anchor route and Raydium CPI layouts pinned to Jupiter's published IDLs:
// https://github.com/jup-ag/jupiter-amm-implementation/blob/cc068c9d1df0060c62f9a8a4fc37ea13ea7b9b39/idls/jupiter_aggregator_v6.json
// https://github.com/jup-ag/jupiter-amm-implementation/blob/cc068c9d1df0060c62f9a8a4fc37ea13ea7b9b39/idls/jupiter_dex_interfaces.json
var (
	jupiterProgram  = solana.MustPublicKeyFromBase58("JUP6LkbZbjS1jKKwapdHNy74zcZ3tLUZoi5QNyVTaV4")
	eventAuthority  = solana.MustPublicKeyFromBase58("D8cy77BBepLMngZx6ZukaTff5hCt1HrWyKk3Hnd9oitf")
	raydiumCPMM     = solana.MustPublicKeyFromBase58("CPMMoo8L3F4NbTegBCKVNunggL7H1ZpdTHKxQB5qKP1C")
	routeDataPrefix = [...]byte{
		229, 23, 203, 151, 122, 227, 173, 42, // Anchor global:route
		1, 0, 0, 0, // A single Borsh RoutePlanStep
		46, 100, 0, 1, // RaydiumCP, 100%, input index 0, output index 1
	}
)

const (
	raydiumAuthoritySeed = "vault_and_lp_mint_auth_seed"
	routeAccountCount    = 23
	staticKeyCount       = 15
	readonlyKeyCount     = 8
	routeDataLength      = 35
)

func verifyRoute(message solana.Message, policy RoutePolicy, in, quoted uint64, slippage uint16) (solana.PublicKey, solana.PublicKey, error) {
	var zero solana.PublicKey
	if !matchStaticKeys(message, policy) || len(message.Instructions) != 1 {
		return zero, zero, errors.New("Jupiter transaction account keys or instruction count differ from policy")
	}
	route := message.Instructions[0]
	if int(route.ProgramIDIndex) >= len(message.AccountKeys) || message.AccountKeys[route.ProgramIDIndex] != jupiterProgram ||
		len(route.Accounts) != routeAccountCount || !slices.Equal(route.Accounts, policy.InstructionAccounts) {
		return zero, zero, errors.New("Jupiter instruction program or account list differs from policy")
	}
	if len(route.Data) != routeDataLength || !bytes.Equal(route.Data[:len(routeDataPrefix)], routeDataPrefix[:]) ||
		binary.LittleEndian.Uint64(route.Data[16:24]) != in ||
		binary.LittleEndian.Uint64(route.Data[24:32]) != quoted ||
		binary.LittleEndian.Uint16(route.Data[32:34]) != slippage ||
		route.Data[34] != 0 {
		return zero, zero, errors.New("Jupiter route uses unsupported instruction data or changed execution terms")
	}
	owner := message.AccountKeys[0]
	inputMint, inputErr := solana.PublicKeyFromBase58(policy.InputMint)
	outputMint, outputErr := solana.PublicKeyFromBase58(policy.OutputMint)
	if inputErr != nil || outputErr != nil || !owner.IsOnCurve() {
		return zero, zero, errors.New("invalid Jupiter owner or asset mint")
	}
	input, _, inputErr := solana.FindAssociatedTokenAddress(owner, inputMint)
	output, _, outputErr := solana.FindAssociatedTokenAddress(owner, outputMint)
	authority, _, authorityErr := solana.FindProgramAddress([][]byte{[]byte(raydiumAuthoritySeed)}, raydiumCPMM)
	if inputErr != nil || outputErr != nil || authorityErr != nil ||
		!matchAccounts(message, route.Accounts, owner, input, output, inputMint, outputMint, authority) {
		return zero, zero, errors.New("Jupiter route has unsupported account identities or permissions")
	}
	return input, output, nil
}

func matchStaticKeys(message solana.Message, policy RoutePolicy) bool {
	if len(message.AccountKeys) != staticKeyCount || len(policy.AccountKeys) != staticKeyCount ||
		policy.ReadonlyUnsignedAccounts != readonlyKeyCount ||
		message.Header != (solana.MessageHeader{
			NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: policy.ReadonlyUnsignedAccounts,
		}) || message.AccountKeys[0].String() != policy.Owner {
		return false
	}
	seen := make(map[solana.PublicKey]bool, staticKeyCount)
	for idx, key := range message.AccountKeys {
		if key.IsZero() || key.String() != policy.AccountKeys[idx] || seen[key] {
			return false
		}
		seen[key] = true
	}
	return true
}

func matchAccounts(
	message solana.Message, indices []uint16, owner, input, output, inputMint, outputMint, authority solana.PublicKey,
) bool {
	type role struct {
		key      solana.PublicKey
		writable bool
	}
	// A zero role key uses the independently pinned key in the policy for
	// pool-specific accounts. Every static key must belong to a listed role.
	roles := [...]role{
		{solana.TokenProgramID, false},
		{owner, true},
		{input, true},
		{output, true},
		{jupiterProgram, false}, // Absent optional destination override.
		{outputMint, false},
		{jupiterProgram, false}, // Absent optional platform fee account.
		{eventAuthority, false},
		{jupiterProgram, false},
		{raydiumCPMM, false},
		{owner, true},
		{authority, false},
		{solana.PublicKey{}, false}, // AMM configuration.
		{solana.PublicKey{}, true},  // Pool state.
		{input, true},
		{output, true},
		{solana.PublicKey{}, true}, // Input vault.
		{solana.PublicKey{}, true}, // Output vault.
		{solana.TokenProgramID, false},
		{solana.TokenProgramID, false},
		{inputMint, false},
		{outputMint, false},
		{solana.PublicKey{}, true}, // Pool observation state.
	}
	used := make(map[uint16]bool, staticKeyCount)
	for position, index := range indices {
		expected := roles[position]
		if index >= staticKeyCount ||
			(!expected.key.IsZero() && message.AccountKeys[index] != expected.key) ||
			(index < staticKeyCount-readonlyKeyCount) != expected.writable {
			return false
		}
		used[index] = true
	}
	return len(used) == staticKeyCount
}
