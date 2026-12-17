package jupiter_autotrade

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_reservation_http"
)

const ControlPath = "/v2/trading-control/"
const ControlTokenEnv = "TRADINGBOT_JUPITER_TRADE_CONTROL_TOKEN"

func NewControlHandler(control *Control, token string) (http.Handler, error) {
	if control == nil || !jupiter_reservation_http.ValidToken(token) {
		return nil, ErrStoreInvalid
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+ControlPath+"mode", func(w http.ResponseWriter, r *http.Request) {
		mode, err := control.Mode(r.Context())
		controlReply(w, mode, err)
	})
	mux.HandleFunc("PUT "+ControlPath+"mode/{field}", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		if !readControlRequest(w, r, &input) || input.Enabled == nil {
			controlReply(w, nil, ErrStoreInvalid)
			return
		}
		mode, err := control.Set(r.Context(), r.PathValue("field"), *input.Enabled)
		controlReply(w, mode, err)
	})
	mux.HandleFunc("GET "+ControlPath+"reviews", func(w http.ResponseWriter, r *http.Request) {
		review, err := control.Waiting(r.Context())
		if err != nil {
			controlReply(w, nil, err)
			return
		}
		result, err := control.LatestResult(r.Context())
		controlReply(w, struct {
			Review *ReviewNotice `json:"review"`
			Result *ReviewResult `json:"result"`
		}{review, result}, err)
	})
	mux.HandleFunc("POST "+ControlPath+"buy-requests", func(w http.ResponseWriter, r *http.Request) {
		var input ManualBuyRequest
		if !readControlRequest(w, r, &input) {
			controlReply(w, nil, ErrStoreInvalid)
			return
		}
		controlReply(w, nil, control.RequestBuy(r.Context(), input))
	})
	mux.HandleFunc("POST "+ControlPath+"reviews/{id}", func(w http.ResponseWriter, r *http.Request) {
		var input struct {
			Approve *bool `json:"approve"`
		}
		if !readControlRequest(w, r, &input) || input.Approve == nil {
			controlReply(w, nil, ErrStoreInvalid)
			return
		}
		controlReply(w, nil, control.Decide(r.Context(), r.PathValue("id"), *input.Approve))
	})
	authorization := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), authorization) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	}), nil
}

func readControlRequest(w http.ResponseWriter, r *http.Request, input any) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 128))
	decoder.DisallowUnknownFields()
	return decoder.Decode(input) == nil && decoder.Decode(new(any)) == io.EOF
}

func controlReply(w http.ResponseWriter, value any, err error) {
	switch {
	case errors.Is(err, ErrStoreInvalid):
		http.Error(w, "invalid_trading_control_request", http.StatusBadRequest)
	case errors.Is(err, ErrStoreConflict), errors.Is(err, ErrReviewUnavailable):
		http.Error(w, "trading_control_conflict", http.StatusConflict)
	case err != nil:
		http.Error(w, "trading_control_unavailable", http.StatusServiceUnavailable)
	case value == nil:
		w.WriteHeader(http.StatusNoContent)
	default:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(value)
	}
}
