package solana_balance

import (
	"context"
	"errors"

	solana "github.com/solana-foundation/solana-go/v2"
)

const FluxBeamProgram = "FLUXubRmkEi2q6K3Y9kBPg9248ggaZVsoSFhtJHSrm1X"

// FluxBeamPool holds the identities encoded in the finalized SPL swap state.
type FluxBeamPool struct {
	Authority  solana.PublicKey
	USDVault   solana.PublicKey
	StockVault solana.PublicKey
	PoolMint   solana.PublicKey
	Fee        solana.PublicKey
}

func (client *Client) FluxBeamPool(ctx context.Context, address, mint string) (FluxBeamPool, error) {
	pool, err := solana.PublicKeyFromBase58(address)
	if err != nil || pool.IsZero() || !IsXStockMint(mint) {
		return FluxBeamPool{}, errors.New("invalid FluxBeam pool or xStock mint")
	}
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if err := client.checkGenesis(ctx); err != nil {
		return FluxBeamPool{}, err
	}
	_, account, err := rpcValue[xStockRPCAccount](ctx, client, "getAccountInfo",
		address, rpcOptions{Commitment: commitment, Encoding: "base64"})
	if err != nil {
		return FluxBeamPool{}, err
	}
	// This is the 324-byte versioned SPL swap layout observed on FluxBeam.
	data, err := account.decode(FluxBeamProgram, 324)
	if err != nil || len(data) != 324 || data[0] != 1 || data[1] != 1 ||
		solana.PublicKeyFromBytes(data[3:35]) != solana.Token2022ProgramID {
		return FluxBeamPool{}, errors.New("unexpected finalized FluxBeam pool state")
	}
	authority, err := solana.CreateProgramAddress([][]byte{pool[:], data[2:3]}, solana.MustPublicKeyFromBase58(FluxBeamProgram))
	if err != nil {
		return FluxBeamPool{}, errors.New("invalid FluxBeam authority")
	}
	vaultA, vaultB := solana.PublicKeyFromBytes(data[35:67]), solana.PublicKeyFromBytes(data[67:99])
	mintA, mintB := solana.PublicKeyFromBytes(data[131:163]), solana.PublicKeyFromBytes(data[163:195])
	stock, usdc := solana.MustPublicKeyFromBase58(mint), solana.MustPublicKeyFromBase58(settlementNativeUSDC)
	var usdVault, stockVault solana.PublicKey
	switch {
	case mintA == usdc && mintB == stock:
		usdVault, stockVault = vaultA, vaultB
	case mintA == stock && mintB == usdc:
		usdVault, stockVault = vaultB, vaultA
	default:
		return FluxBeamPool{}, errors.New("FluxBeam pool has different mints")
	}
	poolMint, fee := solana.PublicKeyFromBytes(data[99:131]), solana.PublicKeyFromBytes(data[195:227])
	if usdVault.IsZero() || stockVault.IsZero() || usdVault == stockVault || poolMint.IsZero() || fee.IsZero() ||
		fee == usdVault || fee == stockVault || poolMint == stock || poolMint == usdc {
		return FluxBeamPool{}, errors.New("invalid finalized FluxBeam vaults or fee account")
	}
	return FluxBeamPool{Authority: authority, USDVault: usdVault, StockVault: stockVault, PoolMint: poolMint, Fee: fee}, nil
}
