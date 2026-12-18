package solana_balance

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	solana "github.com/solana-foundation/solana-go/v2"
)

const (
	xStockDecimals      = 8
	xStockMintTLVOffset = 166 // Base mint, zero padding, then the Mint account type.
	xStockMaxMintBytes  = 4096
	xStockClockBytes    = 40
	xStockSupplyStart   = 36
	xStockSupplyEnd     = 44

	// Token-2022 mint extension IDs and layouts:
	// https://github.com/solana-program/token-2022/tree/main/interface/src/extension
	xStockConfidentialTransferExtension = 4
	xStockDefaultStateExtension         = 6
	xStockPermanentDelegateExtension    = 12
	xStockTransferHookExtension         = 14
	xStockMetadataPointerExtension      = 18
	xStockTokenMetadataExtension        = 19
	xStockScaledUIExtension             = 25
	xStockPausableExtension             = 26
)

var (
	ErrUnsupportedXStockMint  = errors.New("unknown xStock mint")
	ErrUnsupportedXStockState = errors.New("unsupported xStock mint configuration")
	ErrInvalidXStockAmount    = errors.New("invalid raw xStock amount")
)

// XStockMintObservation reports one finalized mint and the Clock from the same
// RPC bank. Issuer authority and extension state are observed facts.
type XStockMintObservation struct {
	Symbol             string                `json:"symbol"`
	Mint               string                `json:"mint"`
	TokenProgram       string                `json:"token_program"`
	Decimals           uint8                 `json:"decimals"`
	SupplyRaw          string                `json:"supply_raw"`
	ContextSlot        uint64                `json:"context_slot"`
	ChainUnixTimestamp int64                 `json:"chain_unix_timestamp"`
	ObservedAt         time.Time             `json:"observed_at"`
	MintDataSHA256     string                `json:"mint_data_sha256"`
	Extensions         []string              `json:"extensions"`
	Permissions        XStockMintPermissions `json:"permissions"`
	Scale              XStockMintScale       `json:"scale"`
}

type XStockMintPermissions struct {
	MintAuthority                   *string `json:"mint_authority"`
	FreezeAuthority                 *string `json:"freeze_authority"`
	PermanentDelegate               *string `json:"permanent_delegate"`
	PauseAuthority                  *string `json:"pause_authority"`
	Paused                          bool    `json:"paused"`
	TransferHookAuthority           *string `json:"transfer_hook_authority"`
	TransferHookProgram             *string `json:"transfer_hook_program"`
	DefaultAccountState             string  `json:"default_account_state"`
	ConfidentialTransferAuthority   *string `json:"confidential_transfer_authority"`
	ConfidentialTransferAutoApprove bool    `json:"confidential_transfer_auto_approve"`
	ConfidentialTransferHasAuditor  bool    `json:"confidential_transfer_has_auditor"`
}

type XStockTransferPolicy struct {
	MintDataSHA256     string
	TransferConfigHash string
	Permissions        XStockMintPermissions
}

// XStockTransferConfigV1 pins the validated mint bytes other than the supply
// counter. The mint, authorities, decimals and extensions are still verified.
const XStockTransferConfigV1 = "transfer_config_v1"

// XStockTransferPolicy reads the finalized mint used to authorize raw token
// transfers. UI scaling uses the separate XStockMint observation and Clock.
func (client *Client) XStockTransferPolicy(ctx context.Context, mint string) (XStockTransferPolicy, error) {
	symbol := XStockSymbol(mint)
	if symbol == "" {
		return XStockTransferPolicy{}, ErrUnsupportedXStockMint
	}
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if err := client.checkGenesis(ctx); err != nil {
		return XStockTransferPolicy{}, err
	}
	_, account, err := rpcValue[xStockRPCAccount](ctx, client, "getAccountInfo",
		mint, rpcOptions{Commitment: commitment, Encoding: "base64"})
	if err != nil {
		return XStockTransferPolicy{}, err
	}
	mintData, err := account.decode(token2022Program, xStockMaxMintBytes)
	if err != nil {
		return XStockTransferPolicy{}, err
	}
	decoded, err := decodeXStockMint(mintData, mint, symbol, 0)
	if err != nil {
		return XStockTransferPolicy{}, err
	}
	digest := sha256.Sum256(mintData)
	transfer := sha256.New()
	transfer.Write([]byte("TradingBot xStock transfer configuration v1\n"))
	transfer.Write(mintData[:xStockSupplyStart])
	transfer.Write(mintData[xStockSupplyEnd:])
	return XStockTransferPolicy{
		MintDataSHA256: hex.EncodeToString(digest[:]), TransferConfigHash: hex.EncodeToString(transfer.Sum(nil)),
		Permissions: decoded.Permissions,
	}, nil
}

// XStockMintScale contains exact decimal representations of on-chain
// coefficients. EffectiveMultiplier applies at the observed chain timestamp.
type XStockMintScale struct {
	Authority           *string `json:"authority"`
	Multiplier          string  `json:"multiplier"`
	NewMultiplier       string  `json:"new_multiplier"`
	NewEffectiveUnix    int64   `json:"new_effective_unix"`
	EffectiveMultiplier string  `json:"effective_multiplier"`
}

var xStockRequiredExtensions = [...]struct {
	kind uint16
	name string
	size int
}{
	{xStockConfidentialTransferExtension, "confidentialTransferMint", 65},
	{xStockDefaultStateExtension, "defaultAccountState", 1},
	{xStockPermanentDelegateExtension, "permanentDelegate", 32},
	{xStockTransferHookExtension, "transferHook", 64},
	{xStockMetadataPointerExtension, "metadataPointer", 64},
	{xStockTokenMetadataExtension, "tokenMetadata", 0}, // variable-length Borsh
	{xStockScaledUIExtension, "scaledUiAmountConfig", 56},
	{xStockPausableExtension, "pausableConfig", 33},
}

type xStockRPCAccount struct {
	Data       []string `json:"data"`
	Owner      string   `json:"owner"`
	Executable *bool    `json:"executable"`
	Lamports   uint64   `json:"lamports"`
	Space      *uint64  `json:"space"`
}

// XStockMint reads only the supported canonical mints, with a matching
// finalized Clock for Scaled UI Amount activation.
func (client *Client) XStockMint(ctx context.Context, mint string) (XStockMintObservation, error) {
	symbol := XStockSymbol(mint)
	if symbol == "" {
		return XStockMintObservation{}, ErrUnsupportedXStockMint
	}
	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if client.genesis != mainnetGenesisHash {
		return XStockMintObservation{}, ErrUnavailable
	}
	if err := client.checkGenesis(ctx); err != nil {
		return XStockMintObservation{}, err
	}
	slot, accounts, err := rpcValue[[]*xStockRPCAccount](ctx, client, "getMultipleAccounts",
		[]string{mint, solana.SysVarClockPubkey.String()}, rpcOptions{Commitment: commitment, Encoding: "base64"})
	if err != nil {
		return XStockMintObservation{}, err
	}
	if len(accounts) != 2 {
		return XStockMintObservation{}, ErrUnavailable
	}
	mintData, err := accounts[0].decode(token2022Program, xStockMaxMintBytes)
	if err != nil {
		return XStockMintObservation{}, err
	}
	clock, err := accounts[1].decode(solana.SysVarPubkey.String(), xStockClockBytes)
	if err != nil || len(clock) != xStockClockBytes || binary.LittleEndian.Uint64(clock[:8]) != slot {
		return XStockMintObservation{}, ErrUnavailable
	}
	unix := int64(binary.LittleEndian.Uint64(clock[32:]))
	if unix <= 0 {
		return XStockMintObservation{}, ErrUnavailable
	}
	observation, err := decodeXStockMint(mintData, mint, symbol, unix)
	if err != nil {
		return XStockMintObservation{}, err
	}
	digest := sha256.Sum256(mintData)
	observation.ContextSlot, observation.ChainUnixTimestamp = slot, unix
	observation.ObservedAt = time.Now().UTC()
	observation.MintDataSHA256 = hex.EncodeToString(digest[:])
	return observation, nil
}

func (account *xStockRPCAccount) decode(owner string, limit int) ([]byte, error) {
	if account == nil || account.Owner != owner || account.Lamports == 0 || account.Executable == nil ||
		*account.Executable || len(account.Data) != 2 || account.Data[1] != "base64" ||
		len(account.Data[0]) > base64.StdEncoding.EncodedLen(limit) {
		return nil, ErrUnavailable
	}
	data, err := base64.StdEncoding.Strict().DecodeString(account.Data[0])
	if err != nil || len(data) == 0 || len(data) > limit || base64.StdEncoding.EncodeToString(data) != account.Data[0] ||
		(account.Space != nil && *account.Space != uint64(len(data))) {
		return nil, ErrUnavailable
	}
	return data, nil
}

func decodeXStockMint(raw []byte, mint, symbol string, unix int64) (XStockMintObservation, error) {
	if len(raw) < xStockMintTLVOffset || len(raw) == 355 || raw[45] != 1 || raw[165] != 1 ||
		binary.LittleEndian.Uint32(raw[:4]) > 1 || binary.LittleEndian.Uint32(raw[46:50]) > 1 ||
		!zeroXStockBytes(raw[82:165]) {
		return XStockMintObservation{}, ErrUnavailable
	}
	if raw[44] != xStockDecimals {
		return XStockMintObservation{}, ErrUnsupportedXStockState
	}
	extensions, err := xStockMintExtensions(raw[xStockMintTLVOffset:])
	if err != nil {
		return XStockMintObservation{}, err
	}
	if len(extensions) != len(xStockRequiredExtensions) {
		return XStockMintObservation{}, ErrUnsupportedXStockState
	}
	names := make([]string, 0, len(xStockRequiredExtensions))
	for _, spec := range xStockRequiredExtensions {
		data, exists := extensions[spec.kind]
		if !exists {
			return XStockMintObservation{}, ErrUnsupportedXStockState
		}
		if spec.size > 0 && len(data) != spec.size {
			return XStockMintObservation{}, ErrUnavailable
		}
		names = append(names, spec.name)
	}
	pointer := solana.PublicKeyFromBytes(extensions[xStockMetadataPointerExtension][32:])
	metadataMint, metadataSymbol, validMetadata := xStockMetadata(extensions[xStockTokenMetadataExtension])
	if !validMetadata {
		return XStockMintObservation{}, ErrUnavailable
	}
	if pointer.String() != mint || metadataMint != pointer || metadataSymbol != symbol {
		return XStockMintObservation{}, ErrUnsupportedXStockState
	}

	permissions, err := xStockPermissions(raw, extensions)
	if err != nil {
		return XStockMintObservation{}, err
	}
	scale, err := xStockScale(extensions[xStockScaledUIExtension], unix)
	if err != nil {
		return XStockMintObservation{}, err
	}
	return XStockMintObservation{
		Symbol: symbol, Mint: mint, TokenProgram: token2022Program, Decimals: raw[44],
		SupplyRaw:  strconv.FormatUint(binary.LittleEndian.Uint64(raw[36:44]), 10),
		Extensions: names, Permissions: permissions, Scale: scale,
	}, nil
}

func xStockMintExtensions(data []byte) (map[uint16][]byte, error) {
	extensions := make(map[uint16][]byte, len(xStockRequiredExtensions))
	for len(data) > 0 {
		if len(data) < 2 || binary.LittleEndian.Uint16(data[:2]) == 0 {
			if !zeroXStockBytes(data) {
				return nil, ErrUnavailable
			}
			break
		}
		if len(data) < 4 {
			return nil, ErrUnavailable
		}
		kind := binary.LittleEndian.Uint16(data[:2])
		size := int(binary.LittleEndian.Uint16(data[2:4]))
		data = data[4:]
		if _, duplicate := extensions[kind]; duplicate || size > len(data) {
			return nil, ErrUnavailable
		}
		extensions[kind], data = data[:size:size], data[size:]
	}
	return extensions, nil
}

func xStockMetadata(data []byte) (solana.PublicKey, string, bool) {
	if len(data) < 64 {
		return solana.PublicKey{}, "", false
	}
	mint := solana.PublicKeyFromBytes(data[32:64])
	name, rest, validName := xStockMetadataString(data[64:])
	symbol, rest, validSymbol := xStockMetadataString(rest)
	_, rest, validURI := xStockMetadataString(rest)
	if !validName || name == "" || !validSymbol || !validURI || len(rest) < 4 {
		return solana.PublicKey{}, "", false
	}
	pairs := binary.LittleEndian.Uint32(rest[:4])
	rest = rest[4:]
	if uint64(pairs) > uint64(len(rest)/8) {
		return solana.PublicKey{}, "", false
	}
	for range pairs {
		_, afterKey, validKey := xStockMetadataString(rest)
		_, afterValue, validValue := xStockMetadataString(afterKey)
		if !validKey || !validValue {
			return solana.PublicKey{}, "", false
		}
		rest = afterValue
	}
	return mint, symbol, len(rest) == 0
}

func xStockMetadataString(data []byte) (string, []byte, bool) {
	if len(data) < 4 {
		return "", nil, false
	}
	size := binary.LittleEndian.Uint32(data[:4])
	data = data[4:]
	if uint64(size) > uint64(len(data)) || !utf8.Valid(data[:size]) {
		return "", nil, false
	}
	return string(data[:size]), data[size:], true
}

func xStockPermissions(raw []byte, extensions map[uint16][]byte) (XStockMintPermissions, error) {
	defaultState := extensions[xStockDefaultStateExtension][0]
	pausable := extensions[xStockPausableExtension]
	hook := extensions[xStockTransferHookExtension]
	confidential := extensions[xStockConfidentialTransferExtension]
	if pausable[32] > 1 || confidential[32] > 1 {
		return XStockMintPermissions{}, ErrUnavailable
	}
	state := ""
	switch defaultState {
	case 1:
		state = "initialized"
	case 2:
		state = "frozen"
	default:
		return XStockMintPermissions{}, ErrUnsupportedXStockState
	}
	return XStockMintPermissions{
		MintAuthority: xStockMintAuthority(raw[:36]), FreezeAuthority: xStockMintAuthority(raw[46:82]),
		PermanentDelegate: xStockPubkey(extensions[xStockPermanentDelegateExtension]),
		PauseAuthority:    xStockPubkey(pausable[:32]), Paused: pausable[32] == 1,
		TransferHookAuthority: xStockPubkey(hook[:32]), TransferHookProgram: xStockPubkey(hook[32:]),
		DefaultAccountState:             state,
		ConfidentialTransferAuthority:   xStockPubkey(confidential[:32]),
		ConfidentialTransferAutoApprove: confidential[32] == 1,
		ConfidentialTransferHasAuditor:  !zeroXStockBytes(confidential[33:]),
	}, nil
}

func xStockScale(data []byte, unix int64) (XStockMintScale, error) {
	current, validCurrent := exactXStockMultiplier(binary.LittleEndian.Uint64(data[32:40]))
	next, validNext := exactXStockMultiplier(binary.LittleEndian.Uint64(data[48:56]))
	if !validCurrent || !validNext {
		return XStockMintScale{}, ErrUnsupportedXStockState
	}
	at := int64(binary.LittleEndian.Uint64(data[40:48]))
	effective := current
	if unix >= at {
		effective = next
	}
	return XStockMintScale{
		Authority: xStockPubkey(data[:32]), Multiplier: current, NewMultiplier: next,
		NewEffectiveUnix: at, EffectiveMultiplier: effective,
	}, nil
}

func exactXStockMultiplier(bits uint64) (string, bool) {
	const mantissaBits = 52
	const exponentBias = 1023
	exponent := int((bits >> mantissaBits) & 0x7ff)
	if bits>>63 != 0 || exponent == 0 || exponent == 0x7ff {
		return "", false
	}
	// Restore the implicit leading bit of this positive, normal IEEE-754
	// coefficient and evaluate it as an exact integer times a power of two.
	mantissa := new(big.Int).SetUint64((bits & ((1 << mantissaBits) - 1)) | (1 << mantissaBits))
	power := exponent - exponentBias - mantissaBits
	if power >= 0 {
		return mantissa.Lsh(mantissa, uint(power)).String(), true
	}
	denominator := new(big.Int).Lsh(big.NewInt(1), uint(-power))
	ratio := new(big.Rat).SetFrac(mantissa, denominator)
	digits := ratio.Denom().BitLen() - 1
	return trimXStockDecimal(ratio.FloatString(digits)), true
}

// NormalizeAmount computes the exact, unrounded scaled UI value. The input is
// the canonical u64 raw token amount used for settlement and accounting.
func (observation XStockMintObservation) NormalizeAmount(raw string) (string, error) {
	amount, valid := parseSettlementAmount(raw)
	if !valid {
		return "", ErrInvalidXStockAmount
	}
	const maximumMultiplierLength = 1076 // Maximum decimal span for a finite f64.
	multiplier := observation.Scale.EffectiveMultiplier
	if XStockSymbol(observation.Mint) != observation.Symbol || observation.Symbol == "" || observation.Decimals != xStockDecimals ||
		observation.TokenProgram != token2022Program || len(multiplier) > maximumMultiplierLength {
		return "", ErrUnsupportedXStockState
	}
	_, fraction, _ := strings.Cut(multiplier, ".")
	ratio, ok := new(big.Rat).SetString(multiplier)
	if !ok || ratio.Sign() <= 0 || trimXStockDecimal(ratio.FloatString(len(fraction))) != multiplier {
		return "", ErrUnsupportedXStockState
	}
	scaled := new(big.Rat).SetFrac(new(big.Int).SetUint64(amount), big.NewInt(100_000_000))
	scaled.Mul(scaled, ratio)
	return trimXStockDecimal(scaled.FloatString(int(observation.Decimals) + len(fraction))), nil
}

func trimXStockDecimal(value string) string {
	if strings.Contains(value, ".") {
		return strings.TrimSuffix(strings.TrimRight(value, "0"), ".")
	}
	return value
}

func xStockMintAuthority(data []byte) *string {
	if binary.LittleEndian.Uint32(data[:4]) == 0 {
		return nil
	}
	return new(solana.PublicKeyFromBytes(data[4:]).String())
}

func xStockPubkey(data []byte) *string {
	key := solana.PublicKeyFromBytes(data)
	if key.IsZero() {
		return nil
	}
	return new(key.String())
}

func zeroXStockBytes(data []byte) bool {
	for _, value := range data {
		if value != 0 {
			return false
		}
	}
	return true
}
