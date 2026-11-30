package solana_kms

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"errors"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/kms"
	"github.com/aws/aws-sdk-go-v2/service/kms/types"
)

const keyARN = "arn:aws:kms:eu-central-1:123456789012:key/12345678-1234-1234-1234-123456789abc"

type fixtureKMS struct {
	published *kms.GetPublicKeyOutput
	private   ed25519.PrivateKey
	request   *kms.SignInput
	replace   bool
	mutate    func(*kms.SignOutput)
	opens     int
}

func (c *fixtureKMS) GetPublicKey(_ context.Context, in *kms.GetPublicKeyInput, _ ...func(*kms.Options)) (*kms.GetPublicKeyOutput, error) {
	c.opens++
	if aws.ToString(in.KeyId) != keyARN {
		return nil, errors.New("wrong key ARN")
	}
	return c.published, nil
}

func (c *fixtureKMS) Sign(_ context.Context, in *kms.SignInput, _ ...func(*kms.Options)) (*kms.SignOutput, error) {
	c.request = in
	if c.replace {
		in.Message[0] ^= 1
	}
	result := &kms.SignOutput{
		KeyId: aws.String(keyARN), SigningAlgorithm: types.SigningAlgorithmSpecEd25519Sha512,
		Signature: ed25519.Sign(c.private, in.Message),
	}
	if c.mutate != nil {
		c.mutate(result)
	}
	return result, nil
}

func newKMSFixture(t *testing.T) (*fixtureKMS, ed25519.PublicKey) {
	t.Helper()
	pub, secret, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return &fixtureKMS{
		private: secret, published: &kms.GetPublicKeyOutput{
			KeyId: aws.String(keyARN), KeySpec: types.KeySpecEccNistEdwards25519,
			KeyUsage: types.KeyUsageTypeSignVerify, PublicKey: der,
			SigningAlgorithms: []types.SigningAlgorithmSpec{types.SigningAlgorithmSpecEd25519Sha512},
		},
	}, pub
}

func TestKeySignsRawEd25519AndPinsThePublicKey(t *testing.T) {
	provider, pub := newKMSFixture(t)
	key, err := Open(t.Context(), provider, keyARN, pub)
	if err != nil {
		t.Fatal(err)
	}
	exposed := key.PublicKey()
	exposed[0] ^= 1
	if !bytes.Equal(key.PublicKey(), pub) {
		t.Fatal("returned public key mutated the bound key")
	}
	message := []byte{128, 1, 0, 0, 7}
	signature, err := key.Sign(t.Context(), message)
	if err != nil || !ed25519.Verify(pub, message, signature) {
		t.Fatalf("raw Ed25519 signature was not usable: %v", err)
	}
	got := provider.request
	if got == nil || !bytes.Equal(got.Message, message) || got.MessageType != types.MessageTypeRaw ||
		got.SigningAlgorithm != types.SigningAlgorithmSpecEd25519Sha512 || aws.ToString(got.KeyId) != keyARN {
		t.Fatal("KMS was not asked to sign the exact message with pure Ed25519")
	}
}

func TestKeyRefusesUnpinnedAndMisreportedKeys(t *testing.T) {
	for _, invalid := range []struct {
		name   string
		change func(*kms.GetPublicKeyOutput)
	}{
		{"wrong ARN", func(r *kms.GetPublicKeyOutput) { r.KeyId = aws.String(keyARN + "0") }},
		{"wrong key spec", func(r *kms.GetPublicKeyOutput) { r.KeySpec = types.KeySpecEccNistP256 }},
		{"wrong key usage", func(r *kms.GetPublicKeyOutput) { r.KeyUsage = types.KeyUsageTypeEncryptDecrypt }},
		{"prehash only", func(r *kms.GetPublicKeyOutput) {
			r.SigningAlgorithms = []types.SigningAlgorithmSpec{types.SigningAlgorithmSpecEd25519PhSha512}
		}},
		{"invalid DER", func(r *kms.GetPublicKeyOutput) { r.PublicKey = []byte{1, 2, 3} }},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			provider, pub := newKMSFixture(t)
			invalid.change(provider.published)
			if _, err := Open(t.Context(), provider, keyARN, pub); err == nil {
				t.Fatal("accepted inconsistent KMS key metadata")
			}
		})
	}
	provider, pub := newKMSFixture(t)
	if _, err := Open(t.Context(), provider, "alias/signer", pub); err == nil || provider.opens != 0 {
		t.Fatal("mutable alias reached KMS")
	}
	_, other := newKMSFixture(t)
	if _, err := Open(t.Context(), provider, keyARN, other); err == nil {
		t.Fatal("accepted a different public key")
	}
}

func TestKeyRefusesBadSignatureAndOversizeMessage(t *testing.T) {
	provider, pub := newKMSFixture(t)
	key, err := Open(t.Context(), provider, keyARN, pub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := key.Sign(t.Context(), make([]byte, 4097)); err == nil || provider.request != nil {
		t.Fatal("oversized message reached KMS")
	}
	provider.mutate = func(r *kms.SignOutput) { r.Signature[0] ^= 1 }
	if _, err := key.Sign(t.Context(), []byte("message")); err == nil {
		t.Fatal("accepted invalid signature")
	}
	provider.mutate = func(r *kms.SignOutput) { r.SigningAlgorithm = types.SigningAlgorithmSpecEd25519PhSha512 }
	if _, err := key.Sign(t.Context(), []byte("message")); err == nil {
		t.Fatal("accepted inconsistent signature algorithm")
	}
	provider.mutate = nil
	provider.replace = true
	if _, err := key.Sign(t.Context(), []byte("message")); err == nil {
		t.Fatal("accepted the client's substituted message")
	}
}
