// Package jupiter_reservation_http exposes the account writer's reservation
// boundary to an authenticated signing service.
package jupiter_reservation_http

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const (
	activePath   = "/v1/reservations/active"
	fencePath    = "/v1/reservations/fence"
	jsonType     = "application/json"
	maxBodyBytes = 64 * 1024
	serverLimit  = 3 * time.Second
	clientLimit  = 5 * time.Second
)

type activeRequest struct {
	IntentID      string `json:"intent_id"`
	ReservationID string `json:"reservation_id"`
}

type fenceRequest struct {
	Reservation jupiter_signing.Reservation   `json:"reservation"`
	Binding     jupiter_signing.SignedBinding `json:"binding"`
}

var bearerPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)

// ValidToken checks the wire format of a configured bearer credential.
func ValidToken(token string) bool {
	return len(token) >= 32 && len(token) <= 256 && bearerPattern.MatchString(token)
}

// Both peers use the same Go wire types. Canonical encoding rejects omitted,
// unknown and repeated fields, including inside the route and signed binding.
func decodeWire(raw []byte, value any) error {
	if err := json.Unmarshal(raw, value); err != nil {
		return errors.New("invalid reservation JSON")
	}
	canonical, err := json.Marshal(value)
	if err != nil || !bytes.Equal(canonical, raw) {
		return errors.New("invalid reservation JSON")
	}
	return nil
}

func validReservation(reservation jupiter_signing.Reservation, intentID, reservationID string) bool {
	return jupiter_execution.ValidID(intentID) && jupiter_execution.ValidID(reservationID) &&
		reservation.IntentID == intentID && reservation.ReservationID == reservationID &&
		solana_balance.ValidAddress(reservation.Route.Owner) && !reservation.Route.ExpiresAt.IsZero() &&
		len(reservation.Route.AccountKeys) > 0 && reservation.Route.AccountKeys[0] == reservation.Route.Owner &&
		validHash(reservation.PolicySHA256) && validHash(reservation.CandidateSHA256)
}

func validFence(request fenceRequest) bool {
	reservation, binding := request.Reservation, request.Binding
	if len(binding.Signature) < 64 || len(binding.Signature) > 88 {
		return false
	}
	signature, err := solana.SignatureFromBase58(binding.Signature)
	_, heightOK := quotes.PositiveAmount(binding.LastValidBlockHeight)
	return validReservation(reservation, reservation.IntentID, reservation.ReservationID) &&
		err == nil && signature != (solana.Signature{}) && signature.String() == binding.Signature &&
		validHash(binding.SignedTransactionSHA256) && heightOK && !binding.ApprovalExpiresAt.IsZero() &&
		!binding.ApprovalExpiresAt.After(reservation.Route.ExpiresAt)
}

func validHash(value string) bool {
	if len(value) != 64 || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}
