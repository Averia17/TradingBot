// Package solana_cdp signs exact messages through Coinbase Developer Platform.
package solana_cdp

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net/http"
	"slices"
	"time"
	"unicode/utf8"

	cdp "github.com/coinbase/cdp-sdk/go"
	"github.com/coinbase/cdp-sdk/go/openapi"
	solana "github.com/solana-foundation/solana-go/v2"
)

const (
	maxTransactionBytes = 1232
	maxApprovalBytes    = 4096
	maxResponseBytes    = 64 << 10
)

func NewClient(apiKeyID, apiKeySecret, walletSecret string) (*openapi.ClientWithResponses, error) {
	client, err := cdp.NewClient(cdp.ClientOptions{APIKeyID: apiKeyID, APIKeySecret: apiKeySecret, WalletSecret: walletSecret})
	if err != nil {
		return nil, errors.New("CDP client unavailable")
	}
	generated, ok := client.ClientInterface.(*openapi.CDPClient)
	if !ok {
		return nil, errors.New("CDP HTTP client unavailable")
	}
	generated.Client = limitedClient{&http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
	return client, nil
}

type limitedClient struct{ http *http.Client }

func (client limitedClient) Do(request *http.Request) (*http.Response, error) {
	response, err := client.http.Do(request)
	if err != nil {
		return nil, err
	}
	if response.ContentLength > maxResponseBytes {
		response.Body.Close()
		return nil, errors.New("CDP response exceeds size limit")
	}
	response.Body = limitedBody{io.LimitReader(response.Body, maxResponseBytes), response.Body}
	return response, nil
}

type limitedBody struct {
	io.Reader
	io.Closer
}

type remoteKey struct {
	client  *openapi.ClientWithResponses
	address solana.PublicKey
}

func (key remoteKey) PublicKey() ed25519.PublicKey { return slices.Clone(key.address[:]) }

type WalletKey struct{ remoteKey }
type ApprovalKey struct{ remoteKey }

// NewKeys binds the CDP client to the pinned public keys without making a request.
func NewKeys(client *openapi.ClientWithResponses, wallet, approval solana.PublicKey) (*WalletKey, *ApprovalKey, error) {
	if client == nil || wallet.IsZero() || approval.IsZero() || wallet == approval {
		return nil, nil, errors.New("CDP requires distinct pinned wallet and approval accounts")
	}
	return &WalletKey{remoteKey{client, wallet}}, &ApprovalKey{remoteKey{client, approval}}, nil
}

// CheckAccounts probes authenticated read access to both pinned accounts.
func CheckAccounts(ctx context.Context, wallet *WalletKey, approval *ApprovalKey) error {
	for _, key := range []remoteKey{wallet.remoteKey, approval.remoteKey} {
		address := key.address.String()
		result, err := key.client.GetSolanaAccountWithResponse(ctx, address)
		if err != nil || result.JSON200 == nil || result.JSON200.Address != address {
			return errors.New("CDP account does not match the pinned public address")
		}
	}
	return nil
}

// CheckSignatures exercises both signing endpoints without a chain RPC or a
// transaction that can land. The probe has no instructions or recent blockhash.
func CheckSignatures(ctx context.Context, wallet *WalletKey, approval *ApprovalKey) error {
	var challenge solana.Hash
	if _, err := rand.Read(challenge[:]); err != nil {
		return errors.New("could not generate CDP signing challenge")
	}
	message := solana.Message{
		Header:          solana.MessageHeader{NumRequiredSignatures: 1},
		AccountKeys:     []solana.PublicKey{wallet.address},
		RecentBlockhash: challenge,
	}
	message.SetVersion(solana.MessageVersionV0)
	wire, err := message.MarshalBinary()
	if err != nil {
		return errors.New("could not encode CDP wallet signing probe")
	}
	if _, err := wallet.Sign(ctx, wire); err != nil {
		return err
	}
	_, err = approval.Sign(ctx, []byte("TradingBot CDP signer diagnostic v1\n"+challenge.String()))
	return err
}

func (key *WalletKey) Sign(ctx context.Context, message []byte) ([]byte, error) {
	invalid := errors.New("CDP requires a canonical Solana message for the pinned wallet")
	// Solana encodes the one-signature vector as a one-byte count and a 64-byte slot.
	const signaturePrefix = 1 + ed25519.SignatureSize
	if len(message) == 0 || len(message)+signaturePrefix > maxTransactionBytes {
		return nil, invalid
	}
	unsigned := make([]byte, signaturePrefix, signaturePrefix+len(message))
	unsigned[0] = 1
	tx, err := solana.TransactionFromBytes(append(unsigned, message...))
	if err != nil || tx.Message.Header.NumRequiredSignatures != 1 ||
		len(tx.Message.AccountKeys) == 0 || tx.Message.AccountKeys[0] != key.address {
		return nil, invalid
	}
	canonical, err := tx.Message.MarshalBinary()
	if err != nil || !bytes.Equal(canonical, message) {
		return nil, invalid
	}
	encoded, err := tx.ToBase64()
	if err != nil {
		return nil, invalid
	}
	network := openapi.SignSolanaTransactionJSONBodyNetworkSolana
	result, err := key.client.SignSolanaTransactionWithResponse(ctx, key.address.String(), &openapi.SignSolanaTransactionParams{},
		openapi.SignSolanaTransactionJSONRequestBody{Transaction: encoded, Network: &network})
	if err != nil || result.JSON200 == nil || len(result.JSON200.SignedTransaction) != len(encoded) {
		return nil, errors.New("CDP transaction signing failed")
	}
	signed, err := solana.TransactionFromBase64(result.JSON200.SignedTransaction)
	if err != nil || len(signed.Signatures) != 1 {
		return nil, errors.New("invalid CDP signed transaction")
	}
	returned, err := signed.Message.MarshalBinary()
	signature := signed.Signatures[0][:]
	if err != nil || !bytes.Equal(returned, message) || !ed25519.Verify(key.PublicKey(), message, signature) {
		return nil, errors.New("CDP transaction signature differs from the verified message or wallet")
	}
	return slices.Clone(signature), nil
}

func (key *ApprovalKey) Sign(ctx context.Context, message []byte) ([]byte, error) {
	if len(message) == 0 || len(message) > maxApprovalBytes || !utf8.Valid(message) {
		return nil, errors.New("invalid CDP approval message")
	}
	result, err := key.client.SignSolanaMessageWithResponse(ctx, key.address.String(), &openapi.SignSolanaMessageParams{},
		openapi.SignSolanaMessageJSONRequestBody{Message: string(message)})
	if err != nil || result.JSON200 == nil || len(result.JSON200.Signature) > 88 {
		return nil, errors.New("CDP approval signing failed")
	}
	signature, err := solana.SignatureFromBase58(result.JSON200.Signature)
	if err != nil || !ed25519.Verify(key.PublicKey(), message, signature[:]) {
		return nil, errors.New("CDP approval signature differs from the approval message or key")
	}
	return slices.Clone(signature[:]), nil
}
