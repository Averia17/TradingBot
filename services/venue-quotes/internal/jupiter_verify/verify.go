// Package jupiter_verify verifies a narrowly scoped Metis candidate before it
// reaches a signer. It does not load signing credentials or submit transactions.
package jupiter_verify

import (
	"bytes"
	"encoding/base64"
	"errors"
	"slices"
	"strconv"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	nativeUSDC           = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	maxTransactionBytes  = 1232
	singleSignatureBytes = 1 + len(solana.Signature{})
)

var ErrExecutionFeeLimit = errors.New("Jupiter transaction fee exceeds the owner policy")

// RoutePolicy is trusted input from the verifier's owner policy. AccountKeys,
// InstructionAccounts, and the header pin the exact independently approved route.
// The caller must establish the account and mint state on chain and check the
// blockhash lifetime and fee before signing. PreparedSwap fields are untrusted.
type RoutePolicy struct {
	Owner                    string            `json:"owner"`
	InputMint                string            `json:"input_mint"`
	OutputMint               string            `json:"output_mint"`
	InputDecimals            uint8             `json:"input_decimals"`
	OutputDecimals           uint8             `json:"output_decimals"`
	InputAmount              string            `json:"input_amount"`
	MinimumOutputAmount      string            `json:"minimum_output_amount"`
	MaximumFeeLamports       string            `json:"maximum_fee_lamports"`
	MaximumSlippageBPS       uint16            `json:"maximum_slippage_bps"`
	AccountKeys              []string          `json:"account_keys"`
	ReadonlyUnsignedAccounts uint8             `json:"readonly_unsigned_accounts"`
	InstructionAccounts      []uint16          `json:"instruction_accounts"`
	ExpiresAt                time.Time         `json:"expires_at"`
	NVDAxCLMM                *NVDAxCLMMProfile `json:"nvdax_clmm,omitempty"`
	ExecutionTransport       string            `json:"execution_transport,omitempty"`
}

// VerifiedSwap retains the authenticated message independently of any mutable
// transaction handed to a signer.
type VerifiedSwap struct {
	unsigned   []byte
	owner      string
	settlement solana_balance.SettlementExpectation
}

// Verify accepts a v0 Jupiter route with one classic SPL Raydium CPMM hop.
// Unknown instructions and layouts, Token-2022, wrapped SOL, lookups, and ancillary fees
// are refused. The supplied time is the verifier's trusted current time.
func Verify(prepared jupiter.PreparedSwap, policy RoutePolicy, now time.Time) (VerifiedSwap, error) {
	if policy.NVDAxCLMM != nil {
		return VerifiedSwap{}, errors.New("NVDAx requires verified chain state")
	}
	inAmount, quotedOut, floor, err := verifyTerms(prepared, policy, now)
	if err != nil {
		return VerifiedSwap{}, err
	}
	tx, raw, err := decodeUnsigned(prepared.TransactionBase64)
	if err != nil {
		return VerifiedSwap{}, err
	}
	input, output, err := verifyRoute(tx.Message, policy, inAmount, quotedOut, prepared.SlippageBPS)
	if err != nil {
		return VerifiedSwap{}, err
	}
	return VerifiedSwap{
		unsigned: raw,
		owner:    policy.Owner,
		settlement: solana_balance.SettlementExpectation{
			InputAccount: input.String(), InputMint: policy.InputMint, InputDecimals: policy.InputDecimals,
			OutputAccount: output.String(), OutputMint: policy.OutputMint, OutputDecimals: policy.OutputDecimals,
			InputAmount:         policy.InputAmount,
			MinimumOutputAmount: strconv.FormatUint(floor, 10),
			MaximumFeeLamports:  policy.MaximumFeeLamports,
		},
	}, nil
}

func verifyTerms(prepared jupiter.PreparedSwap, policy RoutePolicy, now time.Time) (uint64, uint64, uint64, error) {
	if now.IsZero() || !now.Before(policy.ExpiresAt) ||
		prepared.RequestedAt.IsZero() || prepared.ObservedAt.Before(prepared.RequestedAt) ||
		prepared.ObservedAt.After(now) ||
		(prepared.ProviderExpiresAt != nil && !now.Before(*prepared.ProviderExpiresAt)) {
		return 0, 0, 0, errors.New("Jupiter candidate or policy has invalid freshness")
	}
	if !matchesExecutionTransport(prepared, policy) || prepared.State != "prepared" ||
		prepared.Network != quotes.SolanaMainnet || prepared.Router != "metis" ||
		prepared.TransactionVersion != 0 ||
		prepared.Owner != policy.Owner || prepared.InputMint != policy.InputMint ||
		prepared.OutputMint != policy.OutputMint || !allowedPair(prepared, policy) ||
		prepared.InAmount != policy.InputAmount || policy.MaximumSlippageBPS > 10_000 ||
		prepared.SlippageBPS > policy.MaximumSlippageBPS {
		return 0, 0, 0, errors.New("Jupiter candidate differs from the trusted route terms")
	}
	in, validIn := quotes.PositiveAmount(policy.InputAmount)
	quoted, validQuoted := quotes.PositiveAmount(prepared.OutAmount)
	trustedMin, validTrusted := quotes.PositiveAmount(policy.MinimumOutputAmount)
	providerMin, validProvider := quotes.PositiveAmount(prepared.MinOutAmount)
	requestedMin, validRequested := quotes.PositiveAmount(prepared.RequestedMinOutAmount)
	_, validHeight := quotes.PositiveAmount(prepared.LastValidBlockHeight)
	if !validIn || !validQuoted || !validTrusted || !validProvider || !validRequested || !validHeight {
		return 0, 0, 0, errors.New("Jupiter candidate contains invalid raw amounts or block height")
	}
	// Compute a conservative lower bound without overflowing u64. Provider
	// quote rounding above this bound is unsupported.
	scale := 10_000 - uint64(prepared.SlippageBPS)
	floor := (quoted/10_000)*scale + (quoted%10_000)*scale/10_000
	if floor < max(trustedMin, requestedMin, providerMin) {
		return 0, 0, 0, errors.New("Jupiter transaction floor is below the required minimum")
	}
	fee, validFee := quotes.PositiveAmount(prepared.SignatureFeeLamports)
	feeCap, validCap := quotes.PositiveAmount(policy.MaximumFeeLamports)
	if validFee && validCap && fee > feeCap {
		return 0, 0, 0, ErrExecutionFeeLimit
	}
	if !validFee || !validCap ||
		prepared.RentFeeLamports != "0" || (policy.NVDAxCLMM == nil && prepared.PriorityFeeLamports != "0") || prepared.SwapFeeMint != nil ||
		(prepared.SwapFeeBPS != nil && *prepared.SwapFeeBPS != 0) {
		return 0, 0, 0, errors.New("Jupiter candidate fees exceed the supported policy")
	}
	return in, quoted, floor, nil
}

func matchesExecutionTransport(prepared jupiter.PreparedSwap, policy RoutePolicy) bool {
	if prepared.ExecutionTransport != policy.ExecutionTransport {
		return false
	}
	switch policy.ExecutionTransport {
	case "":
		return prepared.SchemaVersion == "1" && prepared.ProviderRequestID != ""
	case jupiter.SolanaRPCTransport:
		return prepared.SchemaVersion == "2" && prepared.ProviderRequestID == "" &&
			policy.NVDAxCLMM != nil && policy.NVDAxCLMM.RouteInstructionFormat == NVDAxRouteV2Format
	default:
		return false
	}
}

func allowedPair(prepared jupiter.PreparedSwap, policy RoutePolicy) bool {
	if policy.InputMint == policy.OutputMint || prepared.AssetMint == solana.WrappedSol.String() {
		return false
	}
	return (prepared.Side == "BUY" && policy.InputMint == nativeUSDC && policy.InputDecimals == 6 &&
		prepared.AssetMint == policy.OutputMint) ||
		(prepared.Side == "SELL" && policy.OutputMint == nativeUSDC && policy.OutputDecimals == 6 &&
			prepared.AssetMint == policy.InputMint)
}

func decodeUnsigned(encoded string) (*solana.Transaction, []byte, error) {
	return decodeUnsignedV0(encoded, false)
}

func decodeUnsignedV0(encoded string, useLookups bool) (*solana.Transaction, []byte, error) {
	if len(encoded) > base64.StdEncoding.EncodedLen(maxTransactionBytes) {
		return nil, nil, errors.New("Jupiter transaction exceeds the wire limit")
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(raw) <= singleSignatureBytes || len(raw) > maxTransactionBytes ||
		base64.StdEncoding.EncodeToString(raw) != encoded {
		return nil, nil, errors.New("invalid Jupiter transaction encoding")
	}
	tx, err := solana.TransactionFromBytes(raw)
	if err != nil || tx.Message.GetVersion() != solana.MessageVersionV0 ||
		len(tx.Signatures) != 1 || tx.Signatures[0] != (solana.Signature{}) ||
		tx.Message.RecentBlockhash == (solana.Hash{}) ||
		(len(tx.Message.AddressTableLookups) != 0) != useLookups || tx.Sanitize() != nil {
		return nil, nil, errors.New("unsupported unsigned Jupiter v0 transaction")
	}
	canonical, err := tx.MarshalBinary()
	if err != nil || !bytes.Equal(raw, canonical) {
		return nil, nil, errors.New("noncanonical unsigned Jupiter v0 transaction")
	}
	return tx, raw, nil
}

// UnsignedTransaction returns a fresh copy of the exact verified transaction.
func (verified VerifiedSwap) UnsignedTransaction() (*solana.Transaction, error) {
	if len(verified.unsigned) == 0 {
		return nil, errors.New("missing verified Jupiter transaction")
	}
	return solana.TransactionFromBytes(bytes.Clone(verified.unsigned))
}

// BindSigned validates the verified owner's signature and binds the expected
// settlement to the exact signed transaction.
func (verified VerifiedSwap) BindSigned(encoded string) (solana_balance.SettlementExpectation, error) {
	if len(verified.unsigned) <= singleSignatureBytes {
		return solana_balance.SettlementExpectation{}, errors.New("missing verified Jupiter transaction")
	}
	signed, err := jupiter.ValidateSignedSwap(encoded, verified.owner)
	if err != nil {
		return solana_balance.SettlementExpectation{}, err
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) != len(verified.unsigned) ||
		!bytes.Equal(raw[singleSignatureBytes:], verified.unsigned[singleSignatureBytes:]) {
		return solana_balance.SettlementExpectation{}, errors.New("signed Jupiter message differs from verified message")
	}
	expected := verified.settlement
	expected.SignedTransactionSHA256 = signed.SHA256
	if !expected.Valid() {
		return solana_balance.SettlementExpectation{}, errors.New("invalid verified Jupiter settlement terms")
	}
	if addresses := expected.LoadedAddresses; addresses != nil {
		expected.LoadedAddresses = &solana_balance.SettlementLoadedAddresses{
			Writable: slices.Clone(addresses.Writable),
			Readonly: slices.Clone(addresses.Readonly),
		}
	}
	return expected, nil
}
