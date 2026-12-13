package solana_balance

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"slices"
	"strconv"

	solana "github.com/solana-foundation/solana-go/v2"
)

const OrcaWhirlpoolProgram = "whirLbMiicVdio4qvUfM5KAg6Ct8VwpYzGff3uctyCc"

const (
	whirlpoolStateSize   = 653
	fixedTickArraySize   = 9988
	dynamicTickArrayMin  = 148
	dynamicTickArrayMax  = 10004
	whirlpoolTicksPerSet = 88
	whirlpoolMaxTick     = 443636
)

type OrcaWhirlpool struct {
	MintA, MintB   solana.PublicKey
	VaultA, VaultB solana.PublicKey
	Oracle         solana.PublicKey
}

// OrcaWhirlpool verifies finalized pool and tick accounts for one native
// USDC/xStock pair. Layouts are from github.com/orca-so/whirlpools.
func (client *Client) OrcaWhirlpool(ctx context.Context, address, mint string, ticks [3]solana.PublicKey, aToB bool) (OrcaWhirlpool, error) {
	invalid := errors.New("Orca Whirlpool does not match the authorized USDC pair and ticks")
	pool, err := solana.PublicKeyFromBase58(address)
	if err != nil || pool.IsZero() || !IsXStockMint(mint) {
		return OrcaWhirlpool{}, invalid
	}
	keys := []string{address}
	for _, tick := range ticks {
		if tick.IsZero() || tick == pool {
			return OrcaWhirlpool{}, invalid
		}
		if label := tick.String(); !slices.Contains(keys, label) {
			keys = append(keys, label)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if err := client.checkGenesis(ctx); err != nil {
		return OrcaWhirlpool{}, err
	}
	_, accounts, err := rpcValue[[]*xStockRPCAccount](ctx, client, "getMultipleAccounts", keys,
		rpcOptions{Commitment: commitment, Encoding: "base64"})
	if err != nil || len(accounts) != len(keys) {
		return OrcaWhirlpool{}, ErrUnavailable
	}
	data, err := accounts[0].decode(OrcaWhirlpoolProgram, whirlpoolStateSize)
	if err != nil || len(data) != whirlpoolStateSize || !whirlpoolDiscriminator(data, "Whirlpool") {
		return OrcaWhirlpool{}, invalid
	}
	profile := OrcaWhirlpool{
		MintA: solana.PublicKeyFromBytes(data[101:133]), VaultA: solana.PublicKeyFromBytes(data[133:165]),
		MintB: solana.PublicKeyFromBytes(data[181:213]), VaultB: solana.PublicKeyFromBytes(data[213:245]),
	}
	usdc, stock := solana.MustPublicKeyFromBase58(settlementNativeUSDC), solana.MustPublicKeyFromBase58(mint)
	if !((profile.MintA == usdc && profile.MintB == stock) || (profile.MintA == stock && profile.MintB == usdc)) ||
		profile.VaultA.IsZero() || profile.VaultB.IsZero() || profile.VaultA == profile.VaultB {
		return OrcaWhirlpool{}, invalid
	}
	program := solana.MustPublicKeyFromBase58(OrcaWhirlpoolProgram)
	canonical, err := solana.CreateProgramAddress([][]byte{[]byte("whirlpool"), data[8:40], profile.MintA[:], profile.MintB[:], data[43:45], data[40:41]}, program)
	if err != nil || canonical != pool {
		return OrcaWhirlpool{}, invalid
	}
	profile.Oracle, _, err = solana.FindProgramAddress([][]byte{[]byte("oracle"), pool[:]}, program)
	spacing := int32(binary.LittleEndian.Uint16(data[41:43]))
	current := int32(binary.LittleEndian.Uint32(data[81:85]))
	if err != nil || spacing == 0 || current < -whirlpoolMaxTick || current > whirlpoolMaxTick {
		return OrcaWhirlpool{}, invalid
	}
	for i, key := range keys[1:] {
		account := accounts[i+1]
		if account == nil && expectedEmptyWhirlpoolTick(key, pool, program, current, spacing, aToB) {
			continue
		}
		tick, err := account.decode(OrcaWhirlpoolProgram, dynamicTickArrayMax)
		if err != nil || !validWhirlpoolTick(tick, key, pool, program, spacing) {
			return OrcaWhirlpool{}, invalid
		}
	}
	return profile, nil
}

func validWhirlpoolTick(data []byte, key string, pool, program solana.PublicKey, spacing int32) bool {
	var owner []byte
	switch {
	case len(data) == fixedTickArraySize && whirlpoolDiscriminator(data, "TickArray"):
		owner = data[len(data)-32:]
	case len(data) >= dynamicTickArrayMin && whirlpoolDiscriminator(data, "DynamicTickArray"):
		owner = data[12:44]
	default:
		return false
	}
	start := int32(binary.LittleEndian.Uint32(data[8:12]))
	if !bytes.Equal(owner, pool[:]) || start%(spacing*whirlpoolTicksPerSet) != 0 {
		return false
	}
	return whirlpoolTickPDA(key, pool, program, start)
}

func expectedEmptyWhirlpoolTick(key string, pool, program solana.PublicKey, current, spacing int32, aToB bool) bool {
	// Orca's sparse swap sequence allows canonical, uninitialized arrays in
	// exactly the three positions reachable from the current tick.
	width := spacing * whirlpoolTicksPerSet
	start := current - current%width
	if start > current {
		start -= width
	}
	step := width
	if aToB {
		step = -width
	} else if current+spacing >= start+width {
		start += width
	}
	for i := int32(0); i < 3; i++ {
		tick := start + i*step
		if tick <= whirlpoolMaxTick && tick+width > -whirlpoolMaxTick && whirlpoolTickPDA(key, pool, program, tick) {
			return true
		}
	}
	return false
}

func whirlpoolTickPDA(key string, pool, program solana.PublicKey, start int32) bool {
	address, _, err := solana.FindProgramAddress([][]byte{[]byte("tick_array"), pool[:], []byte(strconv.FormatInt(int64(start), 10))}, program)
	return err == nil && address.String() == key
}

func whirlpoolDiscriminator(data []byte, name string) bool {
	value := sha256.Sum256([]byte("account:" + name))
	return bytes.Equal(data[:8], value[:8])
}
