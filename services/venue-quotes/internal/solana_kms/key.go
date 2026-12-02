// Package solana_kms binds raw Ed25519 signing to a specific AWS KMS key.
package solana_kms

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"

	"filippo.io/edwards25519"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

const (
	requestTimeout = 5 * time.Second
	maxRawBytes    = 4096
	algorithm      = types.SigningAlgorithmSpecEd25519Sha512
)

var (
	kmsKeyResource = regexp.MustCompile(`^key/([0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}|mrk-[0-9a-f]{32})$`)
	accountID      = regexp.MustCompile(`^[0-9]{12}$`)
	regionName     = regexp.MustCompile(`^[a-z]{2}(?:-[a-z0-9]+)+-[1-9][0-9]*$`)
)

// API is the subset of the AWS SDK client needed on the signing host.
type API interface {
	GetPublicKey(context.Context, *kms.GetPublicKeyInput, ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error)
	Sign(context.Context, *kms.SignInput, ...func(*kms.Options)) (*kms.SignOutput, error)
}

type Key struct {
	client API
	arn    string
	public ed25519.PublicKey
}

// ValidateIdentity checks a pinned key's configuration without calling AWS.
func ValidateIdentity(keyARN string, expected ed25519.PublicKey) (region string, err error) {
	parsed, err := arn.Parse(keyARN)
	point, pointErr := new(edwards25519.Point).SetBytes(expected)
	if err != nil || parsed.Partition != "aws" || parsed.Service != "kms" ||
		!regionName.MatchString(parsed.Region) || !accountID.MatchString(parsed.AccountID) || !kmsKeyResource.MatchString(parsed.Resource) ||
		pointErr != nil || !bytes.Equal(point.Bytes(), expected) ||
		new(edwards25519.Point).MultByCofactor(point).Equal(edwards25519.NewIdentityPoint()) == 1 {
		return "", errors.New("invalid KMS key ARN or expected Ed25519 public key")
	}
	return parsed.Region, nil
}

// Open pins both an immutable key ARN and the public key from verified policy.
func Open(ctx context.Context, client API, keyARN string, expected ed25519.PublicKey) (*Key, error) {
	if client == nil {
		return nil, errors.New("missing KMS client")
	}
	if _, err := ValidateIdentity(keyARN, expected); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	result, err := client.GetPublicKey(ctx, &kms.GetPublicKeyInput{KeyId: aws.String(keyARN)})
	if err != nil {
		return nil, fmt.Errorf("read KMS public key: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if result == nil || aws.ToString(result.KeyId) != keyARN || result.KeySpec != types.KeySpecEccNistEdwards25519 ||
		result.KeyUsage != types.KeyUsageTypeSignVerify || !slices.Contains(result.SigningAlgorithms, algorithm) {
		return nil, errors.New("KMS key metadata does not match the pinned Ed25519 signing key")
	}
	published, err := x509.ParsePKIXPublicKey(result.PublicKey)
	public, valid := published.(ed25519.PublicKey)
	if err != nil || !valid || !public.Equal(expected) {
		return nil, errors.New("KMS public key differs from the pinned key")
	}
	return &Key{client: client, arn: keyARN, public: slices.Clone(public)}, nil
}

func (key *Key) PublicKey() ed25519.PublicKey {
	return slices.Clone(key.public)
}

// Sign sends the exact message in RAW mode and verifies the returned signature.
func (key *Key) Sign(ctx context.Context, message []byte) ([]byte, error) {
	if key == nil || key.client == nil || len(message) == 0 || len(message) > maxRawBytes {
		return nil, errors.New("invalid KMS signing message or key")
	}
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	wire := slices.Clone(message)
	result, err := key.client.Sign(ctx, &kms.SignInput{
		KeyId: aws.String(key.arn), Message: slices.Clone(wire), MessageType: types.MessageTypeRaw, SigningAlgorithm: algorithm,
	})
	if err != nil {
		return nil, fmt.Errorf("sign with KMS: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if result == nil || aws.ToString(result.KeyId) != key.arn || result.SigningAlgorithm != algorithm ||
		!ed25519.Verify(key.public, wire, result.Signature) {
		return nil, errors.New("KMS signature does not match the pinned key and message")
	}
	return slices.Clone(result.Signature), nil
}
