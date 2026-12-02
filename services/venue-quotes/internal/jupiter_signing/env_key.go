package jupiter_signing

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"os"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_verify"
)

const (
	WalletSeedEnv        = "TRADINGBOT_JUPITER_WALLET_SEED_B64"
	ApprovalSeedEnv      = "TRADINGBOT_JUPITER_APPROVAL_SEED_B64"
	ApprovalPublicKeyEnv = "TRADINGBOT_JUPITER_APPROVAL_PUBLIC_KEY"
)

// NewFromEnv is for the dedicated signer process. It pins the wallet to the
// signed policy and the approval key to the executor's configured identity.
func NewFromEnv(checker jupiter_verify.SigningPreflight, reservations ReservationSource, policy OwnerPolicy) (*Signer, error) {
	wallet, err := readEnvironmentKey(WalletSeedEnv)
	if err != nil {
		return nil, err
	}
	approval, err := approvalKeyFromEnv()
	if err != nil {
		clear(wallet)
		return nil, err
	}
	signer, err := New(checker, reservations, wallet, approval, policy)
	if err != nil {
		clear(wallet)
		clear(approval)
	}
	return signer, err
}

// NewExternalFromEnv loads the application's approval key while the user's
// wallet retains the transaction signing key.
func NewExternalFromEnv(checker jupiter_verify.SigningPreflight, reservations ReservationSource, policy OwnerPolicy) (*Signer, error) {
	approval, err := approvalKeyFromEnv()
	if err != nil {
		return nil, err
	}
	signer, err := NewWithExternalWallet(checker, reservations, approval, policy)
	if err != nil {
		clear(approval)
	}
	return signer, err
}

func approvalKeyFromEnv() (environmentKey, error) {
	expectedApproval, err := jupiter_execution.DecodeApprovalPublicKey(os.Getenv(ApprovalPublicKeyEnv))
	if err != nil {
		return nil, errors.New(ApprovalPublicKeyEnv + " must pin the executor's Ed25519 approval key")
	}
	approval, err := readEnvironmentKey(ApprovalSeedEnv)
	if err != nil {
		return nil, err
	}
	if !approval.PublicKey().Equal(expectedApproval) {
		clear(approval)
		return nil, errors.New(ApprovalSeedEnv + " does not match the pinned approval public key")
	}
	return approval, nil
}

type environmentKey ed25519.PrivateKey

func readEnvironmentKey(name string) (environmentKey, error) {
	value := os.Getenv(name)
	if len(value) != base64.StdEncoding.EncodedLen(ed25519.SeedSize) {
		return nil, errors.New(name + " must contain a Base64-encoded 32-byte Ed25519 seed")
	}
	seed, err := base64.StdEncoding.Strict().DecodeString(value)
	defer clear(seed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, errors.New(name + " must contain a Base64-encoded 32-byte Ed25519 seed")
	}
	return environmentKey(ed25519.NewKeyFromSeed(seed)), nil
}

func (key environmentKey) PublicKey() ed25519.PublicKey {
	return ed25519.PrivateKey(key).Public().(ed25519.PublicKey)
}

func (key environmentKey) Sign(ctx context.Context, message []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ed25519.Sign(ed25519.PrivateKey(key), message), nil
}
