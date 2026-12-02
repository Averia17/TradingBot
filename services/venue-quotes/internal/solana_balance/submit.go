package solana_balance

import (
	"context"
	"encoding/base64"
)

// SendTransaction offers previously approved bytes to the configured RPC once.
// A returned nil only confirms the RPC echoed the transaction signature.
// The caller must fence the send and observe finality independently.
func (client *Client) SendTransaction(ctx context.Context, encoded, signature string) error {
	if !validBase58(signature, 64, 88) || len(encoded) > base64.StdEncoding.EncodedLen(maxSettlementTransactionBytes) {
		return ErrInvalidSignature
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(raw) == 0 || len(raw) > maxSettlementTransactionBytes || base64.StdEncoding.EncodeToString(raw) != encoded {
		return ErrInvalidSignature
	}
	options := struct {
		Encoding            string `json:"encoding"`
		PreflightCommitment string `json:"preflightCommitment"`
		SkipPreflight       bool   `json:"skipPreflight"`
		MaxRetries          uint   `json:"maxRetries"`
	}{Encoding: "base64", PreflightCommitment: "confirmed"}
	acknowledged, err := rpcCall[string](ctx, client, "sendTransaction", encoded, options)
	if err != nil {
		return err
	}
	if acknowledged != signature {
		return ErrUnavailable
	}
	return nil
}
