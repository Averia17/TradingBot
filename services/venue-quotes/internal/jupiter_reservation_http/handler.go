package jupiter_reservation_http

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
)

// NewHandler exposes only the signer-facing operations of the account writer.
func NewHandler(source jupiter_signing.ReservationSource, token string) (http.Handler, error) {
	if source == nil || !ValidToken(token) {
		return nil, errors.New("reservation bridge requires an account writer and bearer credential")
	}
	handler := &bridge{
		source: source, credential: sha256.Sum256([]byte("Bearer " + token)), slots: make(chan struct{}, 8),
	}
	return handler, nil
}

type bridge struct {
	source     jupiter_signing.ReservationSource
	credential [sha256.Size]byte
	slots      chan struct{}
}

func (handler *bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if (r.URL.Path != activePath && r.URL.Path != fencePath) || r.URL.RawPath != "" {
		http.NotFound(w, r)
		return
	}
	headers := r.Header.Values("Authorization")
	if len(headers) != 1 || !handler.authorized(headers[0]) {
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "reservation authentication required", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "reservation method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.URL.RawQuery != "" || r.URL.ForceQuery {
		http.Error(w, "invalid reservation request", http.StatusBadRequest)
		return
	}
	types := r.Header.Values("Content-Type")
	if len(types) != 1 || types[0] != jsonType || r.Header.Get("Content-Encoding") != "" {
		http.Error(w, "expected reservation JSON", http.StatusUnsupportedMediaType)
		return
	}
	select {
	case handler.slots <- struct{}{}:
		defer func() { <-handler.slots }()
	default:
		http.Error(w, "reservation service unavailable", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), serverLimit)
	defer cancel()
	deadline, _ := ctx.Deadline()
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(deadline)
	_ = controller.SetWriteDeadline(deadline.Add(time.Second))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var limit *http.MaxBytesError
		if errors.As(err, &limit) {
			http.Error(w, "reservation request too large", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "invalid reservation request", http.StatusBadRequest)
		}
		return
	}
	if r.URL.Path == activePath {
		handler.active(ctx, w, body)
	} else {
		handler.fence(ctx, w, body)
	}
}

func (handler *bridge) authorized(header string) bool {
	provided := sha256.Sum256([]byte(header))
	return subtle.ConstantTimeCompare(provided[:], handler.credential[:]) == 1
}

func (handler *bridge) active(ctx context.Context, w http.ResponseWriter, raw []byte) {
	var request activeRequest
	if decodeWire(raw, &request) != nil || !jupiter_execution.ValidID(request.IntentID) || !jupiter_execution.ValidID(request.ReservationID) {
		http.Error(w, "invalid reservation request", http.StatusBadRequest)
		return
	}
	reservation, err := handler.source.ActiveSwap(ctx, request.IntentID, request.ReservationID)
	if err != nil {
		writeSourceError(w, err)
		return
	}
	if !validReservation(reservation, request.IntentID, request.ReservationID) {
		writeSourceError(w, jupiter_signing.ErrReservationStoreUnavailable)
		return
	}
	// An installed signer may still enforce the route's signed upper bound alone.
	if reservation.Route.MaximumSlippageBPS > jupiter.LiveSlippageLimitBPS {
		writeSourceError(w, jupiter_signing.ErrReservation)
		return
	}
	reservation.Route.ExpiresAt = reservation.Route.ExpiresAt.UTC()
	response, err := json.Marshal(reservation)
	if err != nil || len(response) > maxBodyBytes {
		writeSourceError(w, jupiter_signing.ErrReservationStoreUnavailable)
		return
	}
	w.Header().Set("Content-Type", jsonType)
	_, _ = w.Write(response)
}

func (handler *bridge) fence(ctx context.Context, w http.ResponseWriter, raw []byte) {
	var request fenceRequest
	if decodeWire(raw, &request) != nil || !validFence(request) ||
		request.Reservation.Route.ExpiresAt.Location() != time.UTC || request.Binding.ApprovalExpiresAt.Location() != time.UTC {
		http.Error(w, "invalid reservation binding", http.StatusBadRequest)
		return
	}
	if err := handler.source.FenceSignedSwap(ctx, request.Reservation, request.Binding); err != nil {
		writeSourceError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeSourceError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, jupiter_signing.ErrReservation):
		http.Error(w, "active reservation unavailable", http.StatusNotFound)
	case errors.Is(err, jupiter_signing.ErrReservationConflict):
		http.Error(w, "reservation conflict", http.StatusConflict)
	case errors.Is(err, jupiter_signing.ErrInsufficientReservationFunds):
		http.Error(w, "reservation funds unavailable", http.StatusUnprocessableEntity)
	default:
		http.Error(w, "reservation service unavailable", http.StatusServiceUnavailable)
	}
}
