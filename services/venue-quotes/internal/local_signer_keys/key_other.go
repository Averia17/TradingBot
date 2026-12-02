//go:build !windows

package local_signer_keys

import (
	"context"
	"crypto/ed25519"
	"os"
)

type Key struct{}

func CurrentIdentity() (string, error) { return "", ErrUnsupported }

func Create(string) (ed25519.PublicKey, error) { return nil, ErrUnsupported }

func Open(string, ed25519.PublicKey) (*Key, error) { return nil, ErrUnsupported }

func (*Key) PublicKey() ed25519.PublicKey { return nil }

func (*Key) Sign(context.Context, []byte) ([]byte, error) { return nil, ErrUnsupported }

func CreatePrivateJournal(string, []byte) error { return ErrUnsupported }

func WithPrivateJournal(context.Context, string, int64, func(*os.File) error) error {
	return ErrUnsupported
}
