package jupiter_reservation_http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
)

type Client struct {
	origin        string
	authorization string
	http          *http.Client
}

var _ jupiter_signing.ReservationSource = (*Client)(nil)

// NewClient creates a direct HTTPS client, allowing plain HTTP only for an
// explicit numeric loopback address and port.
func NewClient(endpoint, token string) (*Client, error) {
	origin, err := parseOrigin(endpoint)
	if err != nil {
		return nil, err
	}
	if !ValidToken(token) {
		return nil, errors.New("invalid reservation bearer credential")
	}
	transport := &http.Transport{
		DialContext:            (&net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:    2 * time.Second,
		ResponseHeaderTimeout:  clientLimit,
		IdleConnTimeout:        30 * time.Second,
		MaxIdleConnsPerHost:    4,
		MaxConnsPerHost:        8,
		MaxResponseHeaderBytes: 8 * 1024,
		ForceAttemptHTTP2:      true,
		DisableCompression:     true,
	}
	return &Client{
		origin: origin, authorization: "Bearer " + token,
		http: &http.Client{
			Transport: transport, Timeout: clientLimit,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func parseOrigin(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	invalid := errors.New("reservation endpoint must be an HTTPS origin or numeric loopback HTTP origin")
	if err != nil || u.Hostname() == "" || u.User != nil || u.ForceQuery || u.RawQuery != "" ||
		strings.Contains(endpoint, "#") || (u.Path != "" && u.Path != "/") || u.RawPath != "" ||
		strings.HasSuffix(u.Host, ":") {
		return "", invalid
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return "", invalid
		}
	}
	if u.Scheme != "https" && (u.Scheme != "http" || u.Port() == "" || !net.ParseIP(u.Hostname()).IsLoopback()) {
		return "", invalid
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}

func (client *Client) CloseIdleConnections() { client.http.CloseIdleConnections() }

func (client *Client) ActiveSwap(ctx context.Context, intentID, reservationID string) (jupiter_signing.Reservation, error) {
	if !jupiter_execution.ValidID(intentID) || !jupiter_execution.ValidID(reservationID) {
		return jupiter_signing.Reservation{}, jupiter_signing.ErrReservation
	}
	var reservation jupiter_signing.Reservation
	err := client.post(ctx, activePath, activeRequest{IntentID: intentID, ReservationID: reservationID}, http.StatusOK, &reservation)
	if err != nil {
		return jupiter_signing.Reservation{}, err
	}
	if !validReservation(reservation, intentID, reservationID) || reservation.Route.ExpiresAt.Location() != time.UTC {
		return jupiter_signing.Reservation{}, jupiter_signing.ErrReservationStoreUnavailable
	}
	return reservation, nil
}

func (client *Client) FenceSignedSwap(ctx context.Context, reservation jupiter_signing.Reservation, binding jupiter_signing.SignedBinding) error {
	reservation.Route.ExpiresAt = reservation.Route.ExpiresAt.UTC()
	binding.ApprovalExpiresAt = binding.ApprovalExpiresAt.UTC()
	request := fenceRequest{Reservation: reservation, Binding: binding}
	if !validFence(request) {
		return jupiter_signing.ErrReservation
	}
	return client.post(ctx, fencePath, request, http.StatusNoContent, nil)
}

func (client *Client) post(ctx context.Context, path string, input any, expectedStatus int, output any) error {
	raw, err := json.Marshal(input)
	if err != nil || len(raw) > maxBodyBytes {
		return jupiter_signing.ErrReservation
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, client.origin+path, bytes.NewReader(raw))
	if err != nil {
		return jupiter_signing.ErrReservation
	}
	request.Header.Set("Authorization", client.authorization)
	request.Header.Set("Content-Type", jsonType)
	request.Header.Set("Accept", jsonType)
	response, err := client.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return jupiter_signing.ErrReservationStoreUnavailable
	}
	defer response.Body.Close()
	if response.StatusCode != expectedStatus {
		switch response.StatusCode {
		case http.StatusNotFound, http.StatusBadRequest:
			return jupiter_signing.ErrReservation
		case http.StatusConflict:
			return jupiter_signing.ErrReservationConflict
		case http.StatusUnprocessableEntity:
			return jupiter_signing.ErrInsufficientReservationFunds
		default:
			return jupiter_signing.ErrReservationStoreUnavailable
		}
	}
	if output == nil {
		return nil
	}
	if response.Header.Get("Content-Type") != jsonType || response.Header.Get("Content-Encoding") != "" {
		return jupiter_signing.ErrReservationStoreUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxBodyBytes+1))
	if err != nil || len(body) > maxBodyBytes || decodeWire(body, output) != nil {
		return jupiter_signing.ErrReservationStoreUnavailable
	}
	return nil
}
