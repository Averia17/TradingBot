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
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/quotes"
)

var ErrReservation = errors.New("Jupiter swap does not match an active reservation")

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
}

type Request struct {
	IntentID      string
	ReservationID string
	Prepared      jupiter.PreparedSwap
}

type Signer struct {
	checker      jupiter_verify.SigningPreflight
	reservations ReservationSource
	wallet       MessageKey
	approver     MessageKey
	walletPublic ed25519.PublicKey
	approvalKey  ed25519.PublicKey
	owner        string
	policy       OwnerPolicy
}

func New(checker jupiter_verify.SigningPreflight, reservations ReservationSource, wallet, approver MessageKey, policy OwnerPolicy) (*Signer, error) {
	if checker == nil || reservations == nil || wallet == nil || approver == nil ||
		policy.hash == "" || !time.Now().Before(policy.expiresAt) {
		return nil, errors.New("Jupiter signer requires verification, reservations, signing keys and an active policy")
	}
	walletPublic := slices.Clone(wallet.PublicKey())
	approvalKey := slices.Clone(approver.PublicKey())
	if _, err := jupiter_execution.DecodeApprovalPublicKey(base64.StdEncoding.EncodeToString(walletPublic)); err != nil {
		return nil, errors.New("invalid Jupiter wallet signing key")
	}
	if _, err := jupiter_execution.DecodeApprovalPublicKey(base64.StdEncoding.EncodeToString(approvalKey)); err != nil ||
		walletPublic.Equal(approvalKey) || walletPublic.Equal(policy.authority) || approvalKey.Equal(policy.authority) {
		return nil, errors.New("Jupiter wallet, approval and owner policy require distinct Ed25519 keys")
	}
	owner := solana.PublicKeyFromBytes(walletPublic).String()
	if owner != policy.owner {
		return nil, errors.New("Jupiter wallet key does not match the owner policy")
	}
	return &Signer{
		checker: checker, reservations: reservations, wallet: wallet, approver: approver,
		walletPublic: walletPublic, approvalKey: approvalKey,
		owner: owner, policy: policy,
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
	prepared := request.Prepared
	if !jupiter_execution.ValidID(request.IntentID) || !jupiter_execution.ValidID(request.ReservationID) ||
		!jupiter_execution.ValidProviderRequestID(prepared.ProviderRequestID) || prepared.Owner != s.owner {
		return jupiter_execution.Request{}, ErrReservation
	}
	digest, err := PreparedSHA256(prepared)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	reservation, err := s.reservations.ActiveSwap(ctx, request.IntentID, request.ReservationID)
	if err != nil || reservation.IntentID != request.IntentID || reservation.ReservationID != request.ReservationID ||
		reservation.PolicySHA256 != s.policy.hash || reservation.CandidateSHA256 != digest {
		return jupiter_execution.Request{}, ErrReservation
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
		return jupiter_execution.Request{}, ErrReservation
	}
	expiry := reservation.Route.ExpiresAt
	if prepared.ProviderExpiresAt != nil && prepared.ProviderExpiresAt.Before(expiry) {
		expiry = *prepared.ProviderExpiresAt
	}
	if !time.Now().Before(expiry) {
		return jupiter_execution.Request{}, ErrReservation
	}
	ctx, cancel := context.WithDeadline(ctx, expiry)
	defer cancel()
	verified, err := jupiter_verify.VerifyForSigning(ctx, s.checker, prepared, reservation.Route)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	if !s.stillActive(ctx, reservation) {
		return jupiter_execution.Request{}, ErrReservation
	}
	tx, err := verified.UnsignedTransaction()
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	message, err := tx.Message.MarshalBinary()
	if err != nil {
		return jupiter_execution.Request{}, err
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
	settlement, err := verified.BindSigned(encoded)
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	approval, err := json.Marshal(jupiter_execution.Approval{
		SchemaVersion: "2", Network: quotes.SolanaMainnet, Owner: s.owner,
		IntentID: request.IntentID, ReservationID: request.ReservationID, PolicySHA256: s.policy.hash,
		SignedTransactionSHA256: settlement.SignedTransactionSHA256, ProviderRequestID: prepared.ProviderRequestID,
		LastValidBlockHeight: prepared.LastValidBlockHeight, ExpiresAt: expiry.UTC(), Settlement: &settlement,
	})
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	approvalSignature, err := signExact(ctx, s.approver, s.approvalKey, jupiter_execution.ApprovalMessage(approval))
	if err != nil {
		return jupiter_execution.Request{}, err
	}
	binding := SignedBinding{
		SignedTransactionSHA256: settlement.SignedTransactionSHA256, Signature: tx.Signatures[0].String(),
		LastValidBlockHeight: prepared.LastValidBlockHeight, ApprovalExpiresAt: expiry.UTC(),
	}
	if ctx.Err() != nil || s.reservations.FenceSignedSwap(ctx, reservation, binding) != nil || ctx.Err() != nil {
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
