// Package local_signer_keys stores local Ed25519 keys for the isolated signer.
package local_signer_keys

import "errors"

var (
	ErrUnsupported = errors.New("local signer key storage requires Windows DPAPI")
	ErrInvalid     = errors.New("invalid local signer key, storage permissions or public key pin")
	ErrUnavailable = errors.New("local signer key storage unavailable")
)
