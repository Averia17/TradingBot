package solana_balance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"

	solana "github.com/solana-foundation/solana-go/v2"
)

const RaydiumCLMMProgram = "CAMMCzo5YL8w4VFF8KVHrK22GGUsp5VTaW7grrKgrWqK"

const (
	raydiumPoolStateSize = 1544
	poolFlagsOffset      = 389
	poolSeedIndexOffset  = 391
	poolSwapDisabled     = 1 << 4
)

// RaydiumCLMMPool records the accounts read from the finalized pool, rather than
// trusting the same provider to supply both the swap and the account identities.
type RaydiumCLMMPool struct {
	Pool        solana.PublicKey
	Config      solana.PublicKey
	USDVault    solana.PublicKey
	XStockVault solana.PublicKey
	Observation solana.PublicKey
	Bitmap      solana.PublicKey
}

// RaydiumCLMMPool checks the on-chain owner, CLMM layout, PDA, and the exact
// native USDC and xStock mints and decimals before returning the account roles.
func (client *Client) RaydiumCLMMPool(ctx context.Context, address, mint string) (RaydiumCLMMPool, error) {
	pool, err := solana.PublicKeyFromBase58(address)
	if err != nil || pool.IsZero() || xStockSymbol(mint) == "" {
		return RaydiumCLMMPool{}, errors.New("invalid Raydium CLMM pool or xStock mint")
	}
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if err := client.checkGenesis(ctx); err != nil {
		return RaydiumCLMMPool{}, err
	}
	_, account, err := rpcValue[xStockRPCAccount](ctx, client, "getAccountInfo",
		address, rpcOptions{Commitment: commitment, Encoding: "base64"})
	if err != nil {
		return RaydiumCLMMPool{}, err
	}
	data, err := account.decode(RaydiumCLMMProgram, raydiumPoolStateSize)
	if err != nil {
		return RaydiumCLMMPool{}, ErrUnavailable
	}
	return decodeRaydiumCLMMPool(data, pool, solana.MustPublicKeyFromBase58(mint))
}

// The packed Anchor PoolState layout is published by Raydium:
// https://github.com/raydium-io/raydium-clmm/blob/master/programs/amm/src/states/pool.rs
func decodeRaydiumCLMMPool(data []byte, pool, stock solana.PublicKey) (RaydiumCLMMPool, error) {
	invalid := errors.New("Raydium CLMM state differs from the requested USDC pair")
	discriminator := sha256.Sum256([]byte("account:PoolState"))
	if len(data) != raydiumPoolStateSize || !bytes.Equal(data[:8], discriminator[:8]) ||
		data[poolFlagsOffset]&poolSwapDisabled != 0 {
		return RaydiumCLMMPool{}, invalid
	}
	config := solana.PublicKeyFromBytes(data[9:41])
	mint0, mint1 := solana.PublicKeyFromBytes(data[73:105]), solana.PublicKeyFromBytes(data[105:137])
	vault0, vault1 := solana.PublicKeyFromBytes(data[137:169]), solana.PublicKeyFromBytes(data[169:201])
	observation := solana.PublicKeyFromBytes(data[201:233])
	if config.IsZero() || vault0.IsZero() || vault1.IsZero() || vault0 == vault1 || observation.IsZero() ||
		bytes.Compare(mint0[:], mint1[:]) >= 0 {
		return RaydiumCLMMPool{}, invalid
	}
	usdc := solana.MustPublicKeyFromBase58(settlementNativeUSDC)
	usdcVault, stockVault := vault0, vault1
	switch {
	case mint0 == usdc && mint1 == stock && data[233] == 6 && data[234] == xStockDecimals:
	case mint0 == stock && mint1 == usdc && data[233] == xStockDecimals && data[234] == 6:
		usdcVault, stockVault = vault1, vault0
	default:
		return RaydiumCLMMPool{}, invalid
	}
	program := solana.MustPublicKeyFromBase58(RaydiumCLMMProgram)
	seeds := [][]byte{[]byte("pool"), config[:], mint0[:], mint1[:]}
	if seed := data[poolSeedIndexOffset : poolSeedIndexOffset+2]; seed[0] != 0 || seed[1] != 0 {
		seeds = append(seeds, seed)
	}
	expected, err := solana.CreateProgramAddress(append(seeds, data[8:9]), program)
	if err != nil || expected != pool {
		return RaydiumCLMMPool{}, invalid
	}
	bitmap, _, err := solana.FindProgramAddress([][]byte{[]byte("pool_tick_array_bitmap_extension"), pool[:]}, program)
	if err != nil {
		return RaydiumCLMMPool{}, err
	}
	return RaydiumCLMMPool{
		Pool: pool, Config: config, USDVault: usdcVault, XStockVault: stockVault,
		Observation: observation, Bitmap: bitmap,
	}, nil
}
