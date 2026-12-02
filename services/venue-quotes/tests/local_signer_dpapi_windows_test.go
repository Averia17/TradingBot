package tests

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"tradingbot/venue-quotes/internal/local_signer_keys"
)

func TestDPAPIKeyRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wallet.dpapi")
	public, err := local_signer_keys.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) <= ed25519.PrivateKeySize || !bytes.HasPrefix(saved, []byte("TradingBot local signer key v1\n")) {
		t.Fatal("created file is not a versioned protected key")
	}
	if _, err := local_signer_keys.Create(path); !errors.Is(err, os.ErrExist) {
		t.Fatalf("creating an existing key: %v", err)
	}
	again, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(saved, again) {
		t.Fatal("creating an existing key changed the original file")
	}
	key, err := local_signer_keys.Open(path, public)
	if err != nil {
		t.Fatal(err)
	}
	key.PublicKey()[0] ^= 0xff
	message := []byte("TradingBot offline signer key check")
	signature, err := key.Sign(t.Context(), message)
	if err != nil || !ed25519.Verify(public, message, signature) {
		t.Fatal("protected key did not sign with the pinned public key")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := key.Sign(ctx, message); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled signing: %v", err)
	}
}

func TestDPAPIKeyRejectsReplacementAndLooseStorage(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "wallet.dpapi")
	public, err := local_signer_keys.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	wrong := append(ed25519.PublicKey(nil), public...)
	wrong[0] ^= 0xff
	if _, err := local_signer_keys.Open(path, wrong); !errors.Is(err, local_signer_keys.ErrInvalid) {
		t.Fatalf("wrong public key was not rejected: %v", err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	unprotected := filepath.Join(directory, "inherited.dpapi")
	if err := os.WriteFile(unprotected, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := local_signer_keys.Open(unprotected, public); !errors.Is(err, local_signer_keys.ErrInvalid) {
		t.Fatalf("file with inherited ACL was not rejected: %v", err)
	}
	saved[len(saved)-1] ^= 0xff
	if err := os.WriteFile(path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := local_signer_keys.Open(path, public); !errors.Is(err, local_signer_keys.ErrInvalid) {
		t.Fatalf("changed DPAPI blob was not rejected: %v", err)
	}
	if _, err := local_signer_keys.Create("relative.dpapi"); !errors.Is(err, local_signer_keys.ErrInvalid) {
		t.Fatalf("relative file path was not rejected: %v", err)
	}
}

func TestDPAPIConcurrentCreationDoesNotReplaceWinningKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approval.dpapi")
	type result struct {
		public ed25519.PublicKey
		err    error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			public, err := local_signer_keys.Create(path)
			results <- result{public: public, err: err}
		}()
	}
	var pin ed25519.PublicKey
	var conflicts int
	for range 2 {
		attempt := <-results
		switch {
		case attempt.err == nil:
			pin = attempt.public
		case errors.Is(attempt.err, os.ErrExist):
			conflicts++
		default:
			t.Fatalf("creating protected key: %v", attempt.err)
		}
	}
	if conflicts != 1 {
		t.Fatalf("got %d conflicts, want 1", conflicts)
	}
	if _, err := local_signer_keys.Open(path, pin); err != nil {
		t.Fatalf("winning key cannot be opened: %v", err)
	}
}
