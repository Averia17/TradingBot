// Package hyperliquid_signing implements the Mainnet L1 signing wire for a
// single Hyperliquid short or cover order.
package hyperliquid_signing

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"regexp"
	"strings"

	secp "github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"github.com/vmihailenco/msgpack/v5"
	"golang.org/x/crypto/sha3"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/hyperliquid"
)

var (
	addressPattern = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	scalarPattern  = regexp.MustCompile(`^0x[0-9a-fA-F]{1,64}$`)
	domainHash     = exchangeDomain()
	agentTypeHash  = keccak([]byte("Agent(string source,bytes32 connectionId)"))
	mainnetSource  = keccak([]byte("a"))
)

// Keep field order identical to the official Python SDK's ordered action
// dictionary. MessagePack map ordering is part of the signed payload.
type actionWire struct {
	Type     string      `msgpack:"type"`
	Orders   []orderWire `msgpack:"orders"`
	Grouping string      `msgpack:"grouping"`
}

type orderWire struct {
	Asset      uint32        `msgpack:"a"`
	IsBuy      bool          `msgpack:"b"`
	Price      string        `msgpack:"p"`
	Size       string        `msgpack:"s"`
	ReduceOnly bool          `msgpack:"r"`
	Type       orderTypeWire `msgpack:"t"`
}

type orderTypeWire struct {
	Limit limitWire `msgpack:"limit"`
}

type limitWire struct {
	TIF string `msgpack:"tif"`
}

// Digest hashes the Mainnet order scoped to the agent's own account, with no
// vault address and an explicit millisecond expiry. The protocol is pinned to
// hyperliquid-dex/hyperliquid-python-sdk tag 0.24.1.
func Digest(action hyperliquid.OrderAction, nonce, expiresAfter uint64) ([32]byte, error) {
	if nonce == 0 || expiresAfter <= nonce ||
		action.Type != "order" || len(action.Orders) != 1 || action.Grouping != "na" {
		return [32]byte{}, errors.New("invalid Hyperliquid signed action")
	}
	order := action.Orders[0]
	if order.Asset < 110000 || order.IsBuy != order.ReduceOnly || order.Type.Limit.TIF != "Ioc" ||
		!wireAmount(order.Price) || !wireAmount(order.Size) || order.CLOID != "" {
		return [32]byte{}, errors.New("invalid Hyperliquid short or cover")
	}
	projection := actionWire{
		Type:     action.Type,
		Grouping: action.Grouping,
		Orders: []orderWire{{
			Asset: order.Asset, IsBuy: order.IsBuy, Price: order.Price, Size: order.Size,
			ReduceOnly: order.ReduceOnly, Type: orderTypeWire{Limit: limitWire{TIF: order.Type.Limit.TIF}},
		}},
	}
	var packed bytes.Buffer
	encoder := msgpack.NewEncoder(&packed)
	encoder.UseCompactInts(true)
	if err := encoder.Encode(projection); err != nil {
		return [32]byte{}, errors.New("encode Hyperliquid order signing payload")
	}
	var suffix [18]byte
	binary.BigEndian.PutUint64(suffix[:8], nonce)
	// Byte 8 is the absent-vault tag. Byte 9 introduces the expiry.
	binary.BigEndian.PutUint64(suffix[10:], expiresAfter)
	actionHash := keccak(packed.Bytes(), suffix[:])
	agentHash := keccak(agentTypeHash[:], mainnetSource[:], actionHash[:])
	return keccak([]byte{0x19, 0x01}, domainHash[:], agentHash[:]), nil
}

func wireAmount(raw string) bool {
	value := execution.Amount(raw)
	return value != nil && value.Sign() > 0 && (!strings.Contains(raw, ".") || !strings.HasSuffix(raw, "0"))
}

func exchangeDomain() [32]byte {
	typeHash := keccak([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	name := keccak([]byte("Exchange"))
	version := keccak([]byte("1"))
	var chain, contract [32]byte
	binary.BigEndian.PutUint64(chain[24:], 1337)
	return keccak(typeHash[:], name[:], version[:], chain[:], contract[:])
}

// Verify recovers the signer and checks the owner-configured API wallet.
func Verify(digest [32]byte, signature hyperliquid.Signature, expectedAgent string) error {
	if !addressPattern.MatchString(expectedAgent) || (signature.V != 27 && signature.V != 28) {
		return errors.New("invalid Hyperliquid API wallet or recovery identifier")
	}
	r, okR := signatureScalar(signature.R)
	s, okS := signatureScalar(signature.S)
	if !okR || !okS || s.IsOverHalfOrder() {
		return errors.New("invalid Hyperliquid signature scalars")
	}
	var compact [65]byte
	compact[0] = byte(signature.V)
	r.PutBytesUnchecked(compact[1:33])
	s.PutBytesUnchecked(compact[33:])
	key, _, err := ecdsa.RecoverCompact(compact[:], digest[:])
	if err != nil {
		return errors.New("invalid Hyperliquid signature")
	}
	addressHash := keccak(key.SerializeUncompressed()[1:])
	want, err := hex.DecodeString(expectedAgent[2:])
	if err != nil || subtle.ConstantTimeCompare(addressHash[12:], want) != 1 {
		return errors.New("Hyperliquid signature does not match the configured API wallet")
	}
	return nil
}

// Sign creates a canonical EVM signature for a separate, key-holding process.
// The execution HTTP service should only call Verify.
func Sign(digest [32]byte, privateKey [32]byte) (hyperliquid.Signature, error) {
	defer clear(privateKey[:])
	var scalar secp.ModNScalar
	defer scalar.Zero()
	if scalar.SetBytes(&privateKey) != 0 || scalar.IsZero() {
		return hyperliquid.Signature{}, errors.New("invalid Hyperliquid API wallet key")
	}
	key := secp.NewPrivateKey(&scalar)
	defer key.Zero()
	compact := ecdsa.SignCompact(key, digest[:], false)
	if compact[0] != 27 && compact[0] != 28 {
		return hyperliquid.Signature{}, errors.New("unsupported Hyperliquid signature recovery identifier")
	}
	return hyperliquid.Signature{
		R: "0x" + new(big.Int).SetBytes(compact[1:33]).Text(16),
		S: "0x" + new(big.Int).SetBytes(compact[33:]).Text(16),
		V: int(compact[0]),
	}, nil
}

func signatureScalar(raw string) (secp.ModNScalar, bool) {
	var scalar secp.ModNScalar
	if !scalarPattern.MatchString(raw) {
		return scalar, false
	}
	value, _ := new(big.Int).SetString(raw[2:], 16)
	valid := !scalar.SetByteSlice(value.Bytes()) && !scalar.IsZero()
	return scalar, valid
}

func keccak(parts ...[]byte) [32]byte {
	hash := sha3.NewLegacyKeccak256()
	for _, part := range parts {
		hash.Write(part)
	}
	var digest [32]byte
	hash.Sum(digest[:0])
	return digest
}
