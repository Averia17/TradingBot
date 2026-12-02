package jupiter_execution

import "crypto/ed25519"

// InspectApproval verifies and decodes the approval envelope. Callers must
// separately check expiration and bind the actual signed transaction bytes.
func InspectApproval(request Request, key ed25519.PublicKey, owner, policySHA256 string) (Approval, error) {
	if !validApprovalKey(key) {
		return Approval{}, ErrInvalid
	}
	approval, _, err := validateApproval(request, key, owner, policySHA256)
	return approval, err
}
