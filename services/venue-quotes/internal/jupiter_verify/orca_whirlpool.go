package jupiter_verify

import (
	"context"
	"errors"
	"slices"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/solana_balance"
)

// checkOrcaWhirlpoolAccounts binds the RouteV2 CPI to the signed pool and the
// owner's canonical token accounts. WhirlpoolSwapV2 has no optional extras
// in this profile. The three tick indices may name the same valid tick array.
func checkOrcaWhirlpoolAccounts(ctx context.Context, chain xStockSigningChain, message solana.Message,
	resolved solana_balance.LookupTableResolution, policy RoutePolicy, mint string, aToB bool,
) (solana.PublicKey, solana.PublicKey, error) {
	invalid := errors.New("unexpected Orca Whirlpool route accounts or direction")
	reader, ok := chain.(interface {
		OrcaWhirlpool(context.Context, string, string, [3]solana.PublicKey, bool) (solana_balance.OrcaWhirlpool, error)
	})
	indices := policy.InstructionAccounts
	if !ok || policy.ExecutionTransport != jupiter.SolanaRPCTransport || len(indices) != 26 {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	keys := slices.Concat(message.AccountKeys, resolved.Writable, resolved.Readonly)
	for _, index := range indices {
		if int(index) >= len(keys) {
			return solana.PublicKey{}, solana.PublicKey{}, invalid
		}
	}
	ticks := [3]solana.PublicKey{keys[indices[22]], keys[indices[23]], keys[indices[24]]}
	pool, err := reader.OrcaWhirlpool(ctx, policy.NVDAxCLMM.Pool, mint, ticks, aToB)
	if err != nil {
		return solana.PublicKey{}, solana.PublicKey{}, err
	}
	programA, programB := solana.TokenProgramID, solana.Token2022ProgramID
	if pool.MintB == nvdaCLMMUSDC {
		programA, programB = programB, programA
	}
	owner := message.AccountKeys[0]
	ataA, _, errA := solana.FindAssociatedTokenAddressWithProgram(owner, pool.MintA, programA)
	ataB, _, errB := solana.FindAssociatedTokenAddressWithProgram(owner, pool.MintB, programB)
	inMint, outMint, inProgram, outProgram, input, output := pool.MintA, pool.MintB, programA, programB, ataA, ataB
	if !aToB {
		inMint, outMint, inProgram, outProgram, input, output = outMint, inMint, outProgram, inProgram, output, input
	}
	if errA != nil || errB != nil || policy.InputMint != inMint.String() || policy.OutputMint != outMint.String() ||
		!message.IsWritableStatic(input) || !message.IsWritableStatic(output) {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	type role struct {
		key      solana.PublicKey
		writable bool
	}
	roles := []role{
		{owner, true}, {input, true}, {output, true}, {inMint, false}, {outMint, false},
		{inProgram, false}, {outProgram, false}, {jupiterProgram, false}, {eventAuthority, false}, {jupiterProgram, false},
		{solana.MustPublicKeyFromBase58(solana_balance.OrcaWhirlpoolProgram), false},
		{programA, false}, {programB, false}, {solana.MemoProgramID, false}, {owner, true},
		{solana.MustPublicKeyFromBase58(policy.NVDAxCLMM.Pool), true}, {pool.MintA, false}, {pool.MintB, false},
		{ataA, true}, {pool.VaultA, true}, {ataB, true}, {pool.VaultB, true},
		{ticks[0], true}, {ticks[1], true}, {ticks[2], true}, {pool.Oracle, true},
	}
	static := len(message.AccountKeys)
	writableStatic := static - int(message.Header.NumReadonlyUnsignedAccounts)
	seen := map[solana.PublicKey]bool{solana.ComputeBudget: true}
	for i, expected := range roles {
		index := int(indices[i])
		writable := index < writableStatic || (index >= static && index < static+len(resolved.Writable))
		if keys[index] != expected.key || writable != expected.writable {
			return solana.PublicKey{}, solana.PublicKey{}, invalid
		}
		seen[expected.key] = true
	}
	if len(seen) != len(keys) {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	return input, output, nil
}
