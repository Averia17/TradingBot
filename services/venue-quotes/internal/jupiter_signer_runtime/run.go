// Package jupiter_signer_runtime runs the owner-policy-bound signer over stdio.
package jupiter_signer_runtime

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_reservation_http"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	policyPathEnv      = "TRADINGBOT_JUPITER_OWNER_POLICY_PATH"
	policySignatureEnv = "TRADINGBOT_JUPITER_OWNER_POLICY_SIGNATURE_B64"
	policyPublicKeyEnv = "TRADINGBOT_JUPITER_OWNER_POLICY_PUBLIC_KEY"
	reservationURLEnv  = "TRADINGBOT_JUPITER_RESERVATION_URL"
	reservationAuthEnv = "TRADINGBOT_JUPITER_RESERVATION_TOKEN"
	rpcURLEnv          = "TRADINGBOT_SOLANA_RPC_URL"
	maxPolicySize      = 16 << 10
	maxRequestSize     = 16 << 10
)

type chainFactory func(rpcURL, owner string) (*solana_balance.Client, error)

// Run validates a finalized balance read in check mode, or signs exactly one
// reserved request in sign mode. It never submits the produced transaction.
func Run(ctx context.Context, args []string, input io.Reader, output io.Writer, getenv func(string) string, openChain chainFactory,
	wallet, approval jupiter_signing.MessageKey,
) error {
	if len(args) != 1 || (args[0] != "--check" && args[0] != "--sign") {
		return errors.New("usage: jupiter-signer --check | --sign")
	}
	policy, err := ReadOwnerPolicy(getenv)
	if err != nil {
		return err
	}
	reservations, err := jupiter_reservation_http.NewClient(getenv(reservationURLEnv), getenv(reservationAuthEnv))
	if err != nil {
		return errors.New("invalid signer reservation bridge configuration")
	}
	defer reservations.CloseIdleConnections()
	chain, err := openChain(getenv(rpcURLEnv), policy.Owner())
	if err != nil {
		return errors.New("invalid signer Solana RPC configuration")
	}
	defer chain.CloseIdleConnections()
	signer, err := jupiter_signing.New(chain, reservations, wallet, approval, policy)
	if err != nil {
		return err
	}
	if args[0] == "--check" {
		snapshot, err := chain.Balances(ctx, true)
		if err != nil {
			return errors.New("signer could not read a finalized wallet snapshot")
		}
		return json.NewEncoder(output).Encode(struct {
			Owner         string `json:"owner"`
			GenesisHash   string `json:"genesis_hash"`
			PolicySHA256  string `json:"policy_sha256"`
			NativeSlot    uint64 `json:"native_slot"`
			TokenSlot     uint64 `json:"token_slot"`
			Token2022Slot uint64 `json:"token_2022_slot"`
		}{
			Owner: policy.Owner(), GenesisHash: chain.GenesisHash(), PolicySHA256: policy.SHA256(),
			NativeSlot: snapshot.Native.Slot, TokenSlot: snapshot.TokenPrograms[0].Slot, Token2022Slot: snapshot.TokenPrograms[1].Slot,
		})
	}
	request, err := readRequest(input)
	if err != nil {
		return err
	}
	signed, err := signer.Sign(ctx, request)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(signed)
}

// ReadOwnerPolicy authenticates the public policy and detached authority signature.
func ReadOwnerPolicy(getenv func(string) string) (jupiter_signing.OwnerPolicy, error) {
	rawSignature := getenv(policySignatureEnv)
	if len(rawSignature) != base64.StdEncoding.EncodedLen(ed25519.SignatureSize) {
		return jupiter_signing.OwnerPolicy{}, errors.New("missing or invalid owner policy signature")
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(rawSignature)
	if err != nil || len(signature) != ed25519.SignatureSize {
		return jupiter_signing.OwnerPolicy{}, errors.New("missing or invalid owner policy signature")
	}
	authority, err := jupiter_execution.DecodeApprovalPublicKey(getenv(policyPublicKeyEnv))
	if err != nil {
		return jupiter_signing.OwnerPolicy{}, errors.New("missing or invalid owner policy public key")
	}
	path := getenv(policyPathEnv)
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > maxPolicySize {
		return jupiter_signing.OwnerPolicy{}, errors.New("missing or invalid owner policy file")
	}
	file, err := os.Open(path)
	if err != nil {
		return jupiter_signing.OwnerPolicy{}, errors.New("could not open owner policy file")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, maxPolicySize+1))
	if err != nil {
		return jupiter_signing.OwnerPolicy{}, errors.New("could not read owner policy file")
	}
	return jupiter_signing.VerifyOwnerPolicy(raw, signature, authority, time.Now().UTC())
}

func readRequest(input io.Reader) (jupiter_signing.Request, error) {
	raw, err := io.ReadAll(io.LimitReader(input, maxRequestSize+1))
	if err != nil || len(raw) > maxRequestSize {
		return jupiter_signing.Request{}, errors.New("invalid signer request size")
	}
	var request jupiter_signing.Request
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		!jupiter_execution.ValidID(request.IntentID) || !jupiter_execution.ValidID(request.ReservationID) {
		return jupiter_signing.Request{}, errors.New("invalid signer request JSON")
	}
	return request, nil
}
