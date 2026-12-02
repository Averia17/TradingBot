package tests

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
)

func TestReservationBridge_SlippageLimit(t *testing.T) {
	tests := []struct {
		name        string
		inputMint   string
		outputMint  string
		slippageBPS uint16
		wantErr     error
	}{
		{"buy_success", usdcMint, nvdaMint, 10, nil},
		{"buy_above_limit", usdcMint, nvdaMint, 11, jupiter_signing.ErrReservation},
		{"sell_success", nvdaMint, usdcMint, 10, nil},
		{"sell_above_limit", nvdaMint, usdcMint, 11, jupiter_signing.ErrReservation},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reservation := jupiter_signing.Reservation{
				IntentID: buyIntent, ReservationID: buyReservation,
				PolicySHA256: strings.Repeat("a", 64), CandidateSHA256: strings.Repeat("b", 64),
				Route: jupiter_verify.RoutePolicy{
					Owner: fixtureOwner, AccountKeys: []string{fixtureOwner},
					InputMint: tt.inputMint, OutputMint: tt.outputMint,
					MaximumSlippageBPS: tt.slippageBPS, ExpiresAt: time.Now().UTC().Add(time.Minute),
				},
			}
			client := setupReservationBridge(t, reservation)
			got, err := client.ActiveSwap(t.Context(), reservation.IntentID, reservation.ReservationID)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ActiveSwap returned %v, want %v", err, tt.wantErr)
			}
			if tt.wantErr != nil {
				if got.IntentID != "" || got.ReservationID != "" {
					t.Fatal("ActiveSwap returned a rejected reservation")
				}
				return
			}
			if !reflect.DeepEqual(got, reservation) {
				t.Fatalf("ActiveSwap returned %+v, want %+v", got, reservation)
			}
		})
	}
}

func TestReservationBridge_FenceExistingReservation(t *testing.T) {
	expires := time.Now().UTC().Add(time.Minute)
	reservation := jupiter_signing.Reservation{
		IntentID: buyIntent, ReservationID: buyReservation,
		PolicySHA256: strings.Repeat("a", 64), CandidateSHA256: strings.Repeat("b", 64),
		Route: jupiter_verify.RoutePolicy{
			Owner: fixtureOwner, AccountKeys: []string{fixtureOwner}, InputMint: usdcMint, OutputMint: nvdaMint,
			MaximumSlippageBPS: 50, ExpiresAt: expires,
		},
	}
	client := setupReservationBridge(t, reservation)
	binding := jupiter_signing.SignedBinding{
		SignedTransactionSHA256: strings.Repeat("c", 64), Signature: fixtureSignature,
		LastValidBlockHeight: "42", ApprovalExpiresAt: expires,
	}
	if err := client.FenceSignedSwap(t.Context(), reservation, binding); err != nil {
		t.Fatalf("could not fence the existing signed reservation: %v", err)
	}
}
