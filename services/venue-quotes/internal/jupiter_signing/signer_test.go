package jupiter_signing

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_verify"
)

const (
	intentID      = "7c4d4963-94e7-498b-8869-4e46feacbdd0"
	reservationID = "7c4d4963-94e7-498b-8869-4e46feacbdd1"
)

type localKey struct {
	secret ed25519.PrivateKey
	calls  int
}

func testKey(t *testing.T) *localKey {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &localKey{secret: key}
}

func (k *localKey) PublicKey() ed25519.PublicKey {
	return k.secret.Public().(ed25519.PublicKey)
}

func (k *localKey) Sign(_ context.Context, message []byte) ([]byte, error) {
	k.calls++
	return ed25519.Sign(k.secret, message), nil
}

type testReservationSource struct {
	reservation Reservation
	err         error
}

func (source testReservationSource) ActiveSwap(context.Context, string, string) (Reservation, error) {
	return source.reservation, source.err
}

func (testReservationSource) FenceSignedSwap(context.Context, Reservation, SignedBinding) error {
	panic("invalid request reached the reservation fence")
}

type forbiddenPreflight struct{}

func (forbiddenPreflight) FeeForMessage(context.Context, string) (uint64, error) {
	panic("invalid request reached Solana preflight")
}

func (forbiddenPreflight) CheckSubmission(context.Context, string, uint64) error {
	panic("invalid request reached Solana preflight")
}

func TestSignerRefusesMissingExpiredOrMismatchedReservation(t *testing.T) {
	wallet, approval := testKey(t), testKey(t)
	owner := solana.PublicKeyFromBytes(wallet.PublicKey()).String()
	route := jupiter_verify.RoutePolicy{
		Owner: owner, ExpiresAt: time.Now().UTC().Add(time.Minute),
		InputAmount: "100", MinimumOutputAmount: "90", MaximumFeeLamports: "5000",
	}
	policy := signerTestPolicy(t, route, testKey(t))
	request := Request{
		IntentID: intentID, ReservationID: reservationID,
		Prepared: jupiter.PreparedSwap{Owner: owner, ProviderRequestID: "test-request", LastValidBlockHeight: "25"},
	}
	candidateSHA, err := PreparedSHA256(request.Prepared)
	if err != nil {
		t.Fatal(err)
	}
	terms := Reservation{
		IntentID: intentID, ReservationID: reservationID, PolicySHA256: policy.SHA256(), CandidateSHA256: candidateSHA,
		Route: route,
	}
	for _, invalid := range []struct {
		name   string
		change func(*testReservationSource, *Request)
	}{
		{"unavailable reservation", func(s *testReservationSource, _ *Request) { s.err = errors.New("unavailable") }},
		{"expired", func(s *testReservationSource, _ *Request) {
			s.reservation.Route.ExpiresAt = time.Now().Add(-time.Second)
		}},
		{"wrong reservation", func(s *testReservationSource, _ *Request) { s.reservation.ReservationID = intentID }},
		{"wrong intent", func(_ *testReservationSource, r *Request) { r.IntentID = reservationID }},
		{"wrong policy", func(s *testReservationSource, _ *Request) { s.reservation.PolicySHA256 = strings.Repeat("b", 64) }},
		{"wrong owner", func(s *testReservationSource, _ *Request) { s.reservation.Route.Owner = "other" }},
		{"unapproved fee", func(s *testReservationSource, _ *Request) { s.reservation.Route.MaximumFeeLamports = "5001" }},
		{"changed quote", func(_ *testReservationSource, r *Request) { r.Prepared.InAmount = "1" }},
		{"incomplete candidate", func(_ *testReservationSource, _ *Request) {}},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			source := testReservationSource{reservation: terms}
			candidate := request
			invalid.change(&source, &candidate)
			signer, err := New(forbiddenPreflight{}, source, wallet, approval, policy)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := signer.Sign(t.Context(), candidate); err == nil || wallet.calls != 0 || approval.calls != 0 {
				t.Fatal("invalid request reached a signing key")
			}
		})
	}
}

func TestSignerRequiresDistinctKeysAndAReservationSource(t *testing.T) {
	key := testKey(t)
	route := jupiter_verify.RoutePolicy{Owner: solana.PublicKeyFromBytes(key.PublicKey()).String(), ExpiresAt: time.Now().UTC().Add(time.Minute)}
	policy := signerTestPolicy(t, route, testKey(t))
	if _, err := New(forbiddenPreflight{}, testReservationSource{}, key, key, policy); err == nil {
		t.Fatal("same key accepted for wallet and independent approval")
	}
	if _, err := New(forbiddenPreflight{}, nil, key, testKey(t), policy); err == nil {
		t.Fatal("missing reservation source accepted")
	}
	if _, err := New(forbiddenPreflight{}, testReservationSource{}, key, testKey(t), signerTestPolicy(t, route, key)); err == nil {
		t.Fatal("wallet key accepted as its own owner policy authority")
	}
}

func signerTestPolicy(t *testing.T, route jupiter_verify.RoutePolicy, authority *localKey) OwnerPolicy {
	t.Helper()
	profile, err := RouteProfileSHA256(route)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(OwnerPolicyDocument{
		SchemaVersion: "1", Owner: route.Owner, ExpiresAt: route.ExpiresAt.Add(time.Minute),
		Routes: []RouteLimits{{
			ProfileSHA256: profile, MaximumInputAmount: "100", MinimumOutputNumerator: "9", MinimumOutputDenominator: "10",
			MaximumFeeLamports: "5000", MaximumSlippageBPS: 50,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	policy, err := VerifyOwnerPolicy(raw, ed25519.Sign(authority.secret, OwnerPolicyMessage(raw)), authority.PublicKey(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return policy
}
