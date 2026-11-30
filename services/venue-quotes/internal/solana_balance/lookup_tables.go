package solana_balance

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"

	solana "github.com/solana-foundation/solana-go/v2"
)

const (
	maxLookupTablesPerMessage = 32
	maxResolvedV0Accounts     = 64
	lookupTableMetadataBytes  = 56
	lookupTableMaxAddresses   = 256
)

var ErrInvalidLookupTables = errors.New("invalid or unsupported Solana address table lookups")

// LookupTableResolution describes the dynamic keys from one finalized slot.
// The v0 message's full account list is static keys, Writable, then Readonly.
// The context slot is zero when the message contains no lookup tables.
type LookupTableResolution struct {
	ContextSlot uint64
	Writable    solana.PublicKeySlice
	Readonly    solana.PublicKeySlice
}

type lookupTableAccountData struct {
	Owner      string   `json:"owner"`
	Executable *bool    `json:"executable"`
	Lamports   uint64   `json:"lamports"`
	Data       []string `json:"data"`
	Space      *uint64  `json:"space"`
}

// ResolveLookupTables reads the referenced table accounts from the client's
// pinned cluster. It supports unsanitized provider input by checking the v0
// message and limiting the complete key list to 64 accounts before any RPC.
// The returned keys are observations. Authorization must pin the expected keys.
func (client *Client) ResolveLookupTables(ctx context.Context, message solana.Message) (LookupTableResolution, error) {
	if err := ctx.Err(); err != nil {
		return LookupTableResolution{}, err
	}
	if !validLookupMessage(message) {
		return LookupTableResolution{}, ErrInvalidLookupTables
	}
	lookups := message.AddressTableLookups
	if len(lookups) == 0 {
		return LookupTableResolution{}, nil
	}

	ctx, cancel := context.WithTimeout(ctx, rpcTimeout)
	defer cancel()
	if err := client.checkGenesis(ctx); err != nil {
		return LookupTableResolution{}, err
	}
	keys := lookups.GetTableIDs()
	slot, tables, err := rpcValue[[]*lookupTableAccountData](ctx, client, "getMultipleAccounts",
		keys, rpcOptions{Commitment: commitment, Encoding: "base64"})
	if err != nil {
		return LookupTableResolution{}, err
	}
	if len(tables) != len(lookups) {
		return LookupTableResolution{}, ErrUnavailable
	}

	seen := make(map[solana.PublicKey]bool, len(message.AccountKeys)+lookups.NumLookups())
	for _, key := range message.AccountKeys {
		seen[key] = true
	}
	resolved := LookupTableResolution{ContextSlot: slot}
	for i, lookup := range lookups {
		addresses, err := activeLookupAddresses(tables[i], slot)
		if err != nil {
			return LookupTableResolution{}, err
		}
		if !appendLookupAddresses(&resolved.Writable, addresses, lookup.WritableIndexes, seen) ||
			!appendLookupAddresses(&resolved.Readonly, addresses, lookup.ReadonlyIndexes, seen) {
			return LookupTableResolution{}, ErrInvalidLookupTables
		}
	}
	return resolved, nil
}

func validLookupMessage(message solana.Message) bool {
	if message.GetVersion() != solana.MessageVersionV0 || message.IsResolved() ||
		len(message.AddressTableLookups) > maxLookupTablesPerMessage ||
		len(message.AccountKeys)+message.AddressTableLookups.NumLookups() > maxResolvedV0Accounts ||
		message.Sanitize() != nil || message.HasDuplicates() {
		return false
	}
	tables := make(map[solana.PublicKey]bool, len(message.AddressTableLookups))
	for _, lookup := range message.AddressTableLookups {
		if lookup.AccountKey.IsZero() || tables[lookup.AccountKey] {
			return false
		}
		tables[lookup.AccountKey] = true
		var used [lookupTableMaxAddresses]bool
		for _, indexes := range [][]uint8{lookup.WritableIndexes, lookup.ReadonlyIndexes} {
			for _, index := range indexes {
				if used[index] {
					return false
				}
				used[index] = true
			}
		}
	}
	return true
}

func activeLookupAddresses(account *lookupTableAccountData, slot uint64) (solana.PublicKeySlice, error) {
	const keyBytes = len(solana.PublicKey{})
	const maxTableBytes = lookupTableMetadataBytes + lookupTableMaxAddresses*keyBytes
	if account == nil || account.Owner != solana.AddressLookupTableProgramID.String() ||
		account.Executable == nil || *account.Executable || account.Lamports == 0 ||
		len(account.Data) != 2 || account.Data[1] != "base64" ||
		len(account.Data[0]) > base64.StdEncoding.EncodedLen(maxTableBytes) {
		return nil, ErrUnavailable
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(account.Data[0])
	if err != nil || len(raw) < lookupTableMetadataBytes+keyBytes || len(raw) > maxTableBytes ||
		(len(raw)-lookupTableMetadataBytes)%keyBytes != 0 || base64.StdEncoding.EncodeToString(raw) != account.Data[0] ||
		(account.Space != nil && *account.Space != uint64(len(raw))) {
		return nil, ErrUnavailable
	}
	// ALT ProgramState::LookupTable metadata and address warmup:
	// https://github.com/anza-xyz/solana-sdk/blob/d53bde6ec22edcd2c29a844e3b05ecc4270241e0/address-lookup-table-interface/src/state.rs
	lastExtendedSlot := binary.LittleEndian.Uint64(raw[12:20])
	lastExtendedStart := int(raw[20])
	const authorityOption = 21
	addressCount := (len(raw) - lookupTableMetadataBytes) / keyBytes
	if binary.LittleEndian.Uint32(raw[:4]) != 1 || binary.LittleEndian.Uint64(raw[4:12]) != math.MaxUint64 ||
		raw[authorityOption] > 1 || lastExtendedSlot > slot || lastExtendedStart >= addressCount {
		return nil, ErrUnavailable
	}
	for _, padding := range raw[authorityOption+1+int(raw[authorityOption])*keyBytes : lookupTableMetadataBytes] {
		if padding != 0 {
			return nil, ErrUnavailable
		}
	}
	if lastExtendedSlot == slot {
		// During the extension slot, only addresses from earlier slots are active.
		addressCount = lastExtendedStart
	}
	addresses := make(solana.PublicKeySlice, addressCount)
	for i := range addresses {
		start := lookupTableMetadataBytes + i*keyBytes
		addresses[i] = solana.PublicKeyFromBytes(raw[start : start+keyBytes])
	}
	return addresses, nil
}

func appendLookupAddresses(
	destination *solana.PublicKeySlice, addresses solana.PublicKeySlice, indexes []uint8, seen map[solana.PublicKey]bool,
) bool {
	for _, index := range indexes {
		if int(index) >= len(addresses) || seen[addresses[index]] {
			return false
		}
		key := addresses[index]
		seen[key] = true
		*destination = append(*destination, key)
	}
	return true
}
