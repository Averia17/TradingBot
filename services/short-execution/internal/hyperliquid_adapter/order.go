package hyperliquid_adapter

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"tradingbot/short-execution/internal/execution"
	"tradingbot/short-execution/internal/hyperliquid"
	"tradingbot/short-execution/internal/hyperliquid_signing"
)

type unsignedOrder struct {
	Action       hyperliquid.OrderAction `json:"action"`
	Nonce        uint64                  `json:"nonce"`
	VaultAddress *string                 `json:"vaultAddress"`
	ExpiresAfter uint64                  `json:"expiresAfter"`
}

type signedOrder struct {
	unsignedOrder
	Signature hyperliquid.Signature `json:"signature"`
}

func (a *Adapter) Prepare(ctx context.Context, intent execution.Intent) (execution.Prepared, error) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := intent.Validate(now); err != nil {
		return execution.Prepared{}, err
	}
	action, err := a.order(intent)
	if err != nil {
		return execution.Prepared{}, err
	}
	expiry := minTime(intent.ExpiresAt, now.Add(45*time.Second)).Truncate(time.Millisecond)
	liquidation, err := a.preflight(ctx, intent, expiry)
	if err != nil {
		return execution.Prepared{}, err
	}
	raw, err := json.Marshal(unsignedOrder{Action: action, Nonce: uint64(now.UnixMilli()), ExpiresAfter: uint64(expiry.UnixMilli())})
	if err != nil {
		return execution.Prepared{}, err
	}
	return execution.Prepared{
		Intent: intent, MessageBase64: base64.StdEncoding.EncodeToString(raw),
		MessageSHA256: execution.Digest(raw), ExpiresAt: expiry, LiquidationPriceUSD: liquidation,
	}, nil
}

func (a *Adapter) Recheck(ctx context.Context, prepared execution.Prepared) error {
	if _, _, err := a.checkedOrder(prepared); err != nil {
		return err
	}
	_, err := a.preflight(ctx, prepared.Intent, prepared.ExpiresAt)
	return err
}

func (a *Adapter) checkedOrder(prepared execution.Prepared) (unsignedOrder, [32]byte, error) {
	var message unsignedOrder
	var noDigest [32]byte
	raw, err := base64.StdEncoding.Strict().DecodeString(prepared.MessageBase64)
	if err != nil || len(raw) > 1024 || execution.Digest(raw) != prepared.MessageSHA256 ||
		execution.Decode(raw, &message) != nil || message.VaultAddress != nil ||
		message.Nonce == 0 || message.Nonce >= message.ExpiresAfter || message.ExpiresAfter-message.Nonce > 45_000 ||
		message.ExpiresAfter != uint64(prepared.ExpiresAt.UnixMilli()) || prepared.ExpiresAt.After(prepared.Intent.ExpiresAt) ||
		prepared.Intent.Validate(time.UnixMilli(int64(message.Nonce))) != nil {
		return message, noDigest, errors.New("invalid prepared Hyperliquid order")
	}
	expectedAction, err := a.order(prepared.Intent)
	if err != nil {
		return message, noDigest, err
	}
	expected := message
	expected.Action = expectedAction
	canonical, err := json.Marshal(expected)
	if err != nil || !bytes.Equal(raw, canonical) {
		return message, noDigest, errors.New("prepared Hyperliquid action differs from the verified order")
	}
	digest, err := hyperliquid_signing.Digest(message.Action, message.Nonce, message.ExpiresAfter)
	return message, digest, err
}

func (a *Adapter) VerifySigned(prepared execution.Prepared, encoded string) (execution.Signed, error) {
	actualOrder, digest, err := a.checkedOrder(prepared)
	if err != nil {
		return execution.Signed{}, err
	}
	var signed signedOrder
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(raw) > 1536 || execution.Decode(raw, &signed) != nil ||
		hyperliquid_signing.Verify(digest, signed.Signature, a.config.AgentAddress) != nil {
		return execution.Signed{}, errors.New("invalid Hyperliquid API wallet signature")
	}
	canonical, err := json.Marshal(signedOrder{unsignedOrder: actualOrder, Signature: signed.Signature})
	if err != nil || !bytes.Equal(raw, canonical) {
		return execution.Signed{}, errors.New("signed Hyperliquid payload differs from the verified order")
	}
	hash := execution.Digest(raw)
	return execution.Signed{Signature: hash, SHA256: hash, Payload: raw}, nil
}

// SignPrepared is for the separate signer process and offline integration tests.
func SignPrepared(config Config, prepared execution.Prepared, key [32]byte) (string, error) {
	a, err := configured(config)
	if err != nil {
		return "", err
	}
	if !prepared.ExpiresAt.After(time.Now()) {
		return "", errors.New("prepared Hyperliquid order expired")
	}
	message, digest, err := a.checkedOrder(prepared)
	if err != nil {
		return "", err
	}
	sig, err := hyperliquid_signing.Sign(digest, key)
	if err != nil || hyperliquid_signing.Verify(digest, sig, a.config.AgentAddress) != nil {
		return "", errors.New("signer key is not the configured Hyperliquid API wallet")
	}
	raw, err := json.Marshal(signedOrder{unsignedOrder: message, Signature: sig})
	return base64.StdEncoding.EncodeToString(raw), err
}

func (a *Adapter) Broadcast(ctx context.Context, signed execution.Signed) (execution.Submission, error) {
	result, err := a.client.Submit(ctx, signed.Payload)
	if err != nil {
		return execution.Submission{}, err
	}
	if result.Rejected {
		return execution.Submission{Rejected: true}, nil
	}
	if result.Order == nil || result.Order.OID == 0 {
		return execution.Submission{}, errors.New("Hyperliquid submission did not prove an order ID")
	}
	return execution.Submission{OrderID: strconv.FormatUint(result.Order.OID, 10)}, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
