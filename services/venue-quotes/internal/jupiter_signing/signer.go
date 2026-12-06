// Package jupiter_signing verifies and signs an exact swap for an active reservation.
package jupiter_signing

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strconv"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
)

var ErrReservation = errors.New("Jupiter swap does not match an active reservation")
var ErrWalletMode = errors.New("Jupiter wallet mode does not support this signing operation")

// MessageKey may be backed by KMS. Only the signing identity has access to it.
type MessageKey interface {
	PublicKey() ed25519.PublicKey
	Sign(context.Context, []byte) ([]byte, error)
}

// ReservationSource is the trusted account writer's signing boundary. It reads
// an active reservation and atomically holds the funds for its signed payload.
type ReservationSource interface {
	ActiveSwap(context.Context, string, string) (Reservation, error)
	// FenceSignedSwap may succeed only if the reservation is still active with
	// the expected fields, or already fenced for the exact binding. Funds stay
	// held until settlement or proof that the signature can no longer land.
	FenceSignedSwap(context.Context, Reservation, SignedBinding) error
}

// WalletExposureSource durably retains a reservation before releasing unsigned
// bytes to a wallet. FenceSignedSwap requires the exact prior exposure for an
// external signature. Exposure persists past the local approval deadline.
type WalletExposureSource interface {
	ReservationSource
	FenceWalletExposure(context.Context, Reservation, WalletExposure) error
}

type WalletExposure struct {
	UnsignedTransactionSHA256 string    `json:"unsigned_transaction_sha256"`
	RecentBlockhash           string    `json:"recent_blockhash"`
	LastValidBlockHeight      string    `json:"last_valid_block_height"`
	ApprovalExpiresAt         time.Time `json:"approval_expires_at"`
}

type Reservation struct {
	IntentID        string
	ReservationID   string
	PolicySHA256    string
	CandidateSHA256 string
	Route           jupiter_verify.RoutePolicy
}

type SignedBinding struct {
	SignedTransactionSHA256 string
	Signature               string
	LastValidBlockHeight    string
	ApprovalExpiresAt       time.Time
	WalletExposure          *WalletExposure `json:"wallet_exposure,omitempty"`
}

type Request struct {
	IntentID      string               `json:"intent_id"`
	ReservationID string               `json:"reservation_id"`
	Prepared      jupiter.PreparedSwap `json:"prepared"`
}

type Signer struct {
	checker      jupiter_verify.SigningPreflight
	reservations ReservationSource
	exposures    WalletExposureSource
	wallet       MessageKey
	approver     MessageKey
	walletPublic ed25519.PublicKey
	approvalKey  ed25519.PublicKey
	owner        string
	policy       OwnerPolicy
	budget       BudgetStore
}

func New(checker jupiter_verify.SigningPreflight, reservations ReservationSource, wallet, approver MessageKey, policy OwnerPolicy) (*Signer, error) {
	if policy.automatic {
		return nil, ErrAutomationBudget
	}
	return newWalletSigner(checker, reservations, wallet, approver, policy)
}

func NewAutomatic(checker jupiter_verify.SigningPreflight, reservations ReservationSource, wallet, approver MessageKey, policy OwnerPolicy, budget BudgetStore) (*Signer, error) {
	if !policy.AllowsAutomation() || budget == nil {
		return nil, ErrAutomationBudget
	}
	signer, err := newWalletSigner(checker, reservations, wallet, approver, policy)
	if err != nil {
		return nil, err
	}
	signer.budget = budget
	return signer, nil
}

func newWalletSigner(checker jupiter_verify.SigningPreflight, reservations ReservationSource, wallet, approver MessageKey, policy OwnerPolicy) (*Signer, error) {
	if wallet == nil {
		return nil, errors.New("Jupiter signer requires a wallet signing key")
	}
	signer, err := newSigner(checker, reservations, approver, policy, false)
	if err != nil {
		return nil, err
	}
	if !wallet.PublicKey().Equal(signer.walletPublic) {
		return nil, errors.New("Jupiter wallet key does not match the owner policy")
	}
	signer.wallet = wallet
	return signer, nil
}

// NewWithExternalWallet verifies and approves an externally signed swap using
// the wallet identity pinned by the owner policy.
func NewWithExternalWallet(checker jupiter_verify.SigningPreflight, reservations ReservationSource, approver MessageKey, policy OwnerPolicy) (*Signer, error) {
	exposures, supported := reservations.(WalletExposureSource)
	if !supported {
		return nil, errors.New("Jupiter external wallet requires a durable exposure source")
	}
	signer, err := newSigner(checker, reservations, approver, policy, !policy.automatic)
	if err != nil {
		return nil, err
	}
	signer.exposures = exposures
	return signer, nil
}

func newSigner(checker jupiter_verify.SigningPreflight, reservations ReservationSource, approver MessageKey,
	policy OwnerPolicy, allowWalletAuthority bool,
) (*Signer, error) {
	if checker == nil || reservations == nil || approver == nil ||
		policy.hash == "" || !time.Now().Before(policy.expiresAt) {
		return nil, errors.New("Jupiter signer requires verification, reservations, an approval key and an active policy")
	}
	ownerKey, err := solana.PublicKeyFromBase58(policy.owner)
	if err != nil || ownerKey.String() != policy.owner {
		return nil, errors.New("invalid Jupiter policy wallet address")
	}
	walletPublic, err := jupiter_execution.DecodeApprovalPublicKey(base64.StdEncoding.EncodeToString(ownerKey[:]))
	if err != nil {
		return nil, errors.New("invalid Jupiter policy wallet signing key")
	}
	approvalKey, err := jupiter_execution.DecodeApprovalPublicKey(base64.StdEncoding.EncodeToString(approver.PublicKey()))
	if err != nil ||
		walletPublic.Equal(approvalKey) || (!allowWalletAuthority && walletPublic.Equal(policy.authority)) || approvalKey.Equal(policy.authority) {
		return nil, errors.New("Jupiter wallet, approval and owner policy require distinct Ed25519 keys")
	}
	return &Signer{
		checker: checker, reservations: reservations, approver: approver,
		walletPublic: walletPublic, approvalKey: approvalKey,
		owner: policy.owner, policy: policy,
	}, nil
}

// PreparedSHA256 binds the typed quote and exact unsigned transaction to the
// reservation. Both parties use the Go serialized PreparedSwap contract.
func PreparedSHA256(prepared jupiter.PreparedSwap) (string, error) {
	wire, err := json.Marshal(prepared)
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(wire)
	return hex.EncodeToString(digest[:]), nil
}

// Sign releases only the exact verified transaction and its independent v2
// approval. The adapter owns the durable claim and submission.
func (s *Signer) Sign(ctx context.Context, request Request) (jupiter_execution.Request, error) {
	if s.wallet == nil {
		return jupiter_execution.Request{}, ErrWalletMode
	}
	verified, err := s.verifyReserved(ctx, request)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	ctx, cancel := context.WithDeadline(ctx, verified.expiry)
	defer cancel()
	tx, err := verified.swap.UnsignedTransaction()
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	message, err := tx.Message.MarshalBinary()
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	if s.budget != nil {
		base, _ := quotes.PositiveAmount(request.Prepared.SignatureFeeLamports)
		priority, _ := strconv.ParseUint(request.Prepared.PriorityFeeLamports, 10, 64)
		route := verified.reservation.Route
		charge := BudgetCharge{
			PolicySHA256: s.policy.hash, IntentID: request.IntentID, ReservationID: request.ReservationID,
			CandidateSHA256: verified.reservation.CandidateSHA256, InputMint: route.InputMint, InputAmount: route.InputAmount,
			FeeLamports: strconv.FormatUint(base+priority, 10),
		}
		if err := s.budget.Charge(ctx, s.policy.budget, charge); err != nil {
			return jupiter_execution.Request{}, err
		}
	}
	signature, err := signExact(ctx, s.wallet, s.walletPublic, message)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	copy(tx.Signatures[0][:], signature)
	encoded, err := tx.ToBase64()
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	return s.approve(ctx, request, verified, encoded, tx.Signatures[0].String(), nil)
}

// WalletTransaction releases the unchanged unsigned bytes after validating and
// atomically retaining the active reservation for external signing.
func (s *Signer) WalletTransaction(ctx context.Context, request Request) (string, error) {
	if s.exposures == nil {
		return "", ErrWalletMode
	}
	verified, err := s.verifyReserved(ctx, request)
	if err != nil {
		return "", err
	}
	exposure, err := verified.walletExposure(request.Prepared.LastValidBlockHeight)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithDeadline(ctx, verified.expiry)
	defer cancel()
	if ctx.Err() != nil || s.exposures.FenceWalletExposure(ctx, verified.reservation, exposure) != nil || ctx.Err() != nil {
		return "", ErrReservation
	}
	return request.Prepared.TransactionBase64, nil
}

// ApproveWalletTransaction accepts only an exact owner-signed copy of a
// verified candidate whose wallet exposure was already recorded durably.
func (s *Signer) ApproveWalletTransaction(ctx context.Context, request Request, signedTransaction string) (jupiter_execution.Request, error) {
	if s.exposures == nil {
		return jupiter_execution.Request{}, ErrWalletMode
	}
	signed, err := jupiter.ValidateSignedSwap(signedTransaction, s.owner)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	verified, err := s.verifyReserved(ctx, request)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	exposure, err := verified.walletExposure(request.Prepared.LastValidBlockHeight)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	ctx, cancel := context.WithDeadline(ctx, verified.expiry)
	defer cancel()
	return s.approve(ctx, request, verified, signedTransaction, signed.Signature, &exposure)
}

type verifiedReservation struct {
	swap        jupiter_verify.VerifiedSwap
	reservation Reservation
	expiry      time.Time
}

func (verified verifiedReservation) walletExposure(lastValidBlockHeight string) (WalletExposure, error) {
	tx, err := verified.swap.UnsignedTransaction()
	if err != nil {
		return WalletExposure{}, err
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return WalletExposure{}, err
	}
	digest := sha256.Sum256(raw)
	return WalletExposure{
		UnsignedTransactionSHA256: hex.EncodeToString(digest[:]), RecentBlockhash: tx.Message.RecentBlockhash.String(),
		LastValidBlockHeight: lastValidBlockHeight, ApprovalExpiresAt: verified.expiry.UTC(),
	}, nil
}

func (s *Signer) verifyReserved(ctx context.Context, request Request) (verifiedReservation, error) {
	prepared := request.Prepared
	validJupiterOrder := prepared.ExecutionTransport == "" && jupiter_execution.ValidProviderRequestID(prepared.ProviderRequestID)
	validRPCBuild := prepared.ExecutionTransport == jupiter.SolanaRPCTransport && prepared.ProviderRequestID == ""
	if !jupiter_execution.ValidID(request.IntentID) || !jupiter_execution.ValidID(request.ReservationID) ||
		(!validJupiterOrder && !validRPCBuild) || prepared.Owner != s.owner {
		return verifiedReservation{}, ErrReservation
	}
	digest, err := PreparedSHA256(prepared)
	if err != nil {
		return verifiedReservation{}, err
	}
	reservation, err := s.reservations.ActiveSwap(ctx, request.IntentID, request.ReservationID)
	if err != nil || reservation.IntentID != request.IntentID || reservation.ReservationID != request.ReservationID ||
		reservation.PolicySHA256 != s.policy.hash || reservation.CandidateSHA256 != digest {
		return verifiedReservation{}, ErrReservation
	}
	reservation.Route.AccountKeys = slices.Clone(reservation.Route.AccountKeys)
	reservation.Route.InstructionAccounts = slices.Clone(reservation.Route.InstructionAccounts)
	if reservation.Route.NVDAxCLMM != nil {
		profile := *reservation.Route.NVDAxCLMM
		profile.LoadedAddresses.Writable = slices.Clone(profile.LoadedAddresses.Writable)
		profile.LoadedAddresses.Readonly = slices.Clone(profile.LoadedAddresses.Readonly)
		reservation.Route.NVDAxCLMM = &profile
	}
	if !s.policy.allows(reservation.Route, time.Now().UTC()) {
		return verifiedReservation{}, ErrReservation
	}
	expiry := reservation.Route.ExpiresAt
	if prepared.ProviderExpiresAt != nil && prepared.ProviderExpiresAt.Before(expiry) {
		expiry = *prepared.ProviderExpiresAt
	}
	if !time.Now().Before(expiry) {
		return verifiedReservation{}, ErrReservation
	}
	ctx, cancel := context.WithDeadline(ctx, expiry)
	defer cancel()
	swap, err := jupiter_verify.VerifyForSigning(ctx, s.checker, prepared, reservation.Route)
	if err != nil {
		return verifiedReservation{}, err
	}
	if !s.stillActive(ctx, reservation) {
		return verifiedReservation{}, ErrReservation
	}
	return verifiedReservation{swap: swap, reservation: reservation, expiry: expiry}, nil
}

func (s *Signer) approve(ctx context.Context, request Request, verified verifiedReservation,
	encoded, signature string, exposure *WalletExposure,
) (jupiter_execution.Request, error) {
	settlement, err := verified.swap.BindSigned(encoded)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	version := "2"
	if request.Prepared.ExecutionTransport == jupiter.SolanaRPCTransport {
		version = "3"
	}
	approval, err := json.Marshal(jupiter_execution.Approval{
		SchemaVersion: version, Network: quotes.SolanaMainnet, Owner: s.owner,
		IntentID: request.IntentID, ReservationID: request.ReservationID, PolicySHA256: s.policy.hash,
		SignedTransactionSHA256: settlement.SignedTransactionSHA256, ProviderRequestID: request.Prepared.ProviderRequestID,
		ExecutionTransport:   request.Prepared.ExecutionTransport,
		LastValidBlockHeight: request.Prepared.LastValidBlockHeight, ExpiresAt: verified.expiry.UTC(), Settlement: &settlement,
	})
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	approvalSignature, err := signExact(ctx, s.approver, s.approvalKey, jupiter_execution.ApprovalMessage(approval))
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	binding := SignedBinding{
		SignedTransactionSHA256: settlement.SignedTransactionSHA256, Signature: signature,
		LastValidBlockHeight: request.Prepared.LastValidBlockHeight, ApprovalExpiresAt: verified.expiry.UTC(), WalletExposure: exposure,
	}
	if ctx.Err() != nil || s.reservations.FenceSignedSwap(ctx, verified.reservation, binding) != nil || ctx.Err() != nil {
		return jupiter_execution.Request{}, ErrReservation
	}
	return jupiter_execution.Request{
		Approval: base64.StdEncoding.EncodeToString(approval), ApprovalSignature: base64.StdEncoding.EncodeToString(approvalSignature),
		SignedTransaction: encoded,
	}, nil
}

func (s *Signer) stillActive(ctx context.Context, expected Reservation) bool {
	if ctx.Err() != nil {
		return false
	}
	current, err := s.reservations.ActiveSwap(ctx, expected.IntentID, expected.ReservationID)
	return err == nil && ctx.Err() == nil && reflect.DeepEqual(current, expected)
}

func signExact(ctx context.Context, key MessageKey, public ed25519.PublicKey, message []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	signature, err := key.Sign(ctx, slices.Clone(message))
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !ed25519.Verify(public, message, signature) {
		return nil, errors.New("Jupiter signature does not match the authorized message and key")
	}
	return signature, nil
}
