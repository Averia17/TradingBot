package jupiter_verify

import (
	"context"
	"errors"
	"slices"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func checkFluxBeamAccounts(ctx context.Context, chain xStockSigningChain, message solana.Message,
	resolved solana_balance.LookupTableResolution, policy RoutePolicy, mint, side string,
) (solana.PublicKey, solana.PublicKey, error) {
	invalid := errors.New("unexpected FluxBeam route account roles")
	reader, ok := chain.(interface {
		FluxBeamPool(context.Context, string, string) (solana_balance.FluxBeamPool, error)
	})
	if !ok || policy.ExecutionTransport != jupiter.SolanaRPCTransport || len(policy.InstructionAccounts) != 25 ||
		policy.MaximumSlippageBPS != 0 {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	pool, err := reader.FluxBeamPool(ctx, policy.NVDAxCLMM.Pool, mint)
	if err != nil {
		return solana.PublicKey{}, solana.PublicKey{}, err
	}
	owner := message.AccountKeys[0]
	inMint, outMint := nvdaCLMMUSDC, solana.MustPublicKeyFromBase58(mint)
	inProgram, outProgram := solana.TokenProgramID, solana.Token2022ProgramID
	inVault, outVault := pool.USDVault, pool.StockVault
	if side == "SELL" {
		inMint, outMint = outMint, inMint
		inProgram, outProgram = outProgram, inProgram
		inVault, outVault = outVault, inVault
	}
	input, _, inErr := solana.FindAssociatedTokenAddressWithProgram(owner, inMint, inProgram)
	output, _, outErr := solana.FindAssociatedTokenAddressWithProgram(owner, outMint, outProgram)
	if inErr != nil || outErr != nil || !message.IsWritableStatic(input) || !message.IsWritableStatic(output) {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	type role struct {
		key      solana.PublicKey
		writable bool
	}
	roles := []role{
		{owner, true}, {input, true}, {output, true}, {inMint, false}, {outMint, false},
		{inProgram, false}, {outProgram, false}, {jupiterProgram, false}, {eventAuthority, false}, {jupiterProgram, false},
		{solana.MustPublicKeyFromBase58(solana_balance.FluxBeamProgram), false},
		{solana.MustPublicKeyFromBase58(policy.NVDAxCLMM.Pool), false}, {pool.Authority, false},
		{owner, true}, {input, true}, {inVault, true}, {outVault, true}, {output, true}, {pool.PoolMint, true}, {pool.Fee, true},
		{inMint, false}, {outMint, false}, {inProgram, false}, {outProgram, false}, {solana.Token2022ProgramID, false},
	}
	keys := slices.Concat(message.AccountKeys, resolved.Writable, resolved.Readonly)
	static := len(message.AccountKeys)
	writableStatic := static - int(message.Header.NumReadonlyUnsignedAccounts)
	seen := map[solana.PublicKey]bool{solana.ComputeBudget: true}
	for i, expected := range roles {
		index := int(policy.InstructionAccounts[i])
		writable := index < writableStatic || (index >= static && index < static+len(resolved.Writable))
		if index >= len(keys) || keys[index] != expected.key || writable != expected.writable {
			return solana.PublicKey{}, solana.PublicKey{}, invalid
		}
		seen[expected.key] = true
	}
	if len(seen) != len(keys) {
		return solana.PublicKey{}, solana.PublicKey{}, invalid
	}
	return input, output, nil
}
