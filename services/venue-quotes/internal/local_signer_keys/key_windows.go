package local_signer_keys

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	envelopeVersion = "TradingBot local signer key v1\n"
	maxKeyFileSize  = 4096
)

// Key holds only the pinned public key and immutable protected key bytes.
type Key struct {
	public    ed25519.PublicKey
	protected []byte
}

// CurrentIdentity returns the SID bound to the current process's DPAPI data.
func CurrentIdentity() (string, error) {
	sid, err := currentSID()
	if err != nil {
		return "", err
	}
	return sid.String(), nil
}

func currentSID() (*windows.SID, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil {
		return nil, ErrUnavailable
	}
	return user.User.Sid, nil
}

// Create generates a new individually protected key, returning its public key.
// An existing path is never replaced.
func Create(path string) (ed25519.PublicKey, error) {
	path, name, err := keyFilePath(path)
	if err != nil {
		return nil, err
	}
	seed := make([]byte, ed25519.SeedSize)
	defer clear(seed)
	if _, err := rand.Read(seed); err != nil {
		return nil, ErrUnavailable
	}
	entropy := dpapiBlob([]byte(envelopeVersion))
	var output windows.DataBlob
	defer releaseBlob(&output, false)
	input := dpapiBlob(seed)
	if err := windows.CryptProtectData(&input, nil, &entropy, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &output); err != nil ||
		output.Data == nil || output.Size == 0 || output.Size > uint32(maxKeyFileSize-len(envelopeVersion)) {
		return nil, ErrUnavailable
	}
	data := append([]byte(envelopeVersion), unsafe.Slice(output.Data, output.Size)...)
	if err := writeNewKeyFile(path, name, data); err != nil {
		return nil, err
	}
	private := ed25519.NewKeyFromSeed(seed)
	defer clear(private)
	return private.Public().(ed25519.PublicKey), nil
}

// Open loads a protected key only when its decrypted public key matches the pin.
func Open(path string, expected ed25519.PublicKey) (*Key, error) {
	_, name, err := keyFilePath(path)
	if err != nil || len(expected) != ed25519.PublicKeySize {
		return nil, ErrInvalid
	}
	data, err := readKeyFile(name)
	if err != nil {
		return nil, err
	}
	protected, ok := bytes.CutPrefix(data, []byte(envelopeVersion))
	if !ok || len(protected) == 0 {
		return nil, ErrInvalid
	}
	key := &Key{public: slices.Clone(expected), protected: protected}
	private, err := key.unprotect()
	clear(private)
	if err != nil {
		return nil, err
	}
	return key, nil
}

func (key *Key) PublicKey() ed25519.PublicKey { return slices.Clone(key.public) }

func (key *Key) Sign(ctx context.Context, message []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	private, err := key.unprotect()
	defer clear(private)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return ed25519.Sign(private, message), nil
}

func (key *Key) unprotect() (ed25519.PrivateKey, error) {
	if len(key.protected) == 0 {
		return nil, ErrInvalid
	}
	input := dpapiBlob(key.protected)
	entropy := dpapiBlob([]byte(envelopeVersion))
	var output windows.DataBlob
	defer releaseBlob(&output, true)
	if err := windows.CryptUnprotectData(&input, nil, &entropy, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &output); err != nil ||
		output.Data == nil || output.Size != ed25519.SeedSize {
		return nil, ErrInvalid
	}
	private := ed25519.NewKeyFromSeed(unsafe.Slice(output.Data, output.Size))
	if !key.public.Equal(private.Public()) {
		clear(private)
		return nil, ErrInvalid
	}
	return private, nil
}

func dpapiBlob(data []byte) windows.DataBlob {
	return windows.DataBlob{Size: uint32(len(data)), Data: unsafe.SliceData(data)}
}

func releaseBlob(data *windows.DataBlob, wipe bool) {
	if data.Data == nil {
		return
	}
	if wipe {
		clear(unsafe.Slice(data.Data, data.Size))
	}
	_, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(data.Data)))
}
