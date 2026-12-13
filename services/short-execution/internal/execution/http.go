package execution

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"tradingbot/short-execution/internal/journal"
)

type server struct {
	enabled bool
	token   string
	adapter Adapter
	store   *journal.Store
	report  func(context.Context, string, string)
}

var (
	ErrFeeLimit        = errors.New("Hyperliquid fee bound exceeds the owner policy")
	ErrCollateralLimit = errors.New("Hyperliquid order exceeds the available collateral budget")
	ErrMinimumNotional = errors.New("Hyperliquid order is below minimum notional")
	ErrVenueDelegation = errors.New("Hyperliquid requires an active API wallet grant from the configured owner")
)

func Handler(enabled bool, token string, adapter Adapter, store *journal.Store) (http.Handler, error) {
	return HandlerWithAlerts(enabled, token, adapter, store, nil)
}

func HandlerWithAlerts(enabled bool, token string, adapter Adapter, store *journal.Store,
	report func(context.Context, string, string),
) (http.Handler, error) {
	if enabled && (len(token) < 32 || adapter == nil || store == nil) {
		return nil, errors.New("live shorts require an authenticated adapter and durable storage")
	}
	s := server{enabled: enabled, token: token, adapter: adapter, store: store, report: report}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("POST /v1/shorts", s.authorize(s.prepare))
	mux.HandleFunc("GET /v1/shorts/{id}", s.authorize(s.get))
	mux.HandleFunc("POST /v1/shorts/{id}/submit", s.authorize(s.submit))
	mux.HandleFunc("POST /v1/shorts/{id}/reconcile", s.authorize(s.reconcile))
	return mux, nil
}

func (s server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"execution_mode": "live", "shorts_enabled": s.enabled})
}

func (s server) ready(w http.ResponseWriter, r *http.Request) {
	if !s.enabled {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"checks": map[string]string{"shorts": "disabled"}})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	checks := map[string]string{"journal_db": "ok", "venue_delegation": "probe_unavailable"}
	if s.store.Ping(ctx) != nil {
		checks["journal_db"] = "database_unavailable"
	}
	if venue, ok := s.adapter.(interface{ CheckDelegation(context.Context) error }); ok {
		switch err := venue.CheckDelegation(ctx); {
		case err == nil:
			checks["venue_delegation"] = "ok"
		case errors.Is(err, ErrVenueDelegation):
			checks["venue_delegation"] = "owner_grant_inactive_or_missing"
		default:
			checks["venue_delegation"] = "api_read_failed"
		}
	}
	status := http.StatusOK
	if checks["journal_db"] != "ok" || checks["venue_delegation"] != "ok" {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, map[string]any{"checks": checks})
}

func (s server) alert(ctx context.Context, code, id string) {
	if s.report != nil {
		s.report(ctx, code, id)
	}
}

func (s server) venueAlert(w http.ResponseWriter, r *http.Request, code, id string, err error) {
	status, reason := http.StatusUnprocessableEntity, ""
	switch {
	case errors.Is(err, ErrFeeLimit):
		reason = "execution_fee_limit"
	case errors.Is(err, ErrCollateralLimit):
		reason = "collateral_limit"
	case errors.Is(err, ErrMinimumNotional):
		reason = "minimum_notional"
	case errors.Is(err, ErrVenueDelegation):
		reason = "venue_delegation_inactive"
	case errors.Is(err, context.DeadlineExceeded):
		status, reason = http.StatusGatewayTimeout, "venue_timeout"
	}
	writeShortProblem(w, status, code, reason)
	if reason != "" {
		code = reason
	}
	s.alert(r.Context(), code, id)
}

func (s server) authorize(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.enabled {
			fail(w, http.StatusForbidden, "shorts_disabled")
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(token), []byte(s.token)) != 1 {
			fail(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		next(w, r.WithContext(ctx))
	}
}

func (s server) prepare(w http.ResponseWriter, r *http.Request) {
	var intent Intent
	raw, err := readJSON(w, r, &intent)
	if err != nil || !intent.hasWireFields(raw) || intent.Venue != s.adapter.Venue() || !idPattern.MatchString(intent.ID) {
		fail(w, http.StatusBadRequest, "invalid_live_short_intent")
		return
	}
	hash := Digest(raw)
	entry, err := s.store.Get(r.Context(), intent.ID)
	switch {
	case err == nil:
		if entry.IntentHash != hash || entry.Scope != s.adapter.Scope() {
			fail(w, http.StatusConflict, "intent_conflict")
			return
		}
		writeJSON(w, http.StatusOK, entry)
		return
	case !errors.Is(err, journal.ErrNotFound):
		storageError(w, err)
		return
	}
	if intent.Validate(time.Now()) != nil {
		fail(w, http.StatusBadRequest, "invalid_live_short_intent")
		return
	}
	candidate, err := s.adapter.Prepare(r.Context(), intent)
	if err != nil {
		s.venueAlert(w, r, "venue_preparation_refused", intent.ID, err)
		return
	}
	msg, err := base64.StdEncoding.Strict().DecodeString(candidate.MessageBase64)
	if err != nil || len(msg) == 0 || len(msg) > 1232 || candidate.MessageSHA256 != Digest(msg) ||
		candidate.Intent != intent || !candidate.ExpiresAt.After(time.Now()) ||
		candidate.ExpiresAt.After(intent.ExpiresAt) {
		fail(w, http.StatusBadGateway, "invalid_venue_preparation")
		return
	}
	prepared, err := json.Marshal(candidate)
	if err != nil {
		fail(w, http.StatusBadGateway, "invalid_venue_preparation")
		return
	}
	entry, created, err := s.store.Stage(r.Context(), journal.Draft{
		ID: intent.ID, Scope: s.adapter.Scope(), IntentHash: hash, Prepared: prepared, ExpiresAt: candidate.ExpiresAt,
	})
	if err != nil {
		if errors.Is(err, journal.ErrConflict) || errors.Is(err, journal.ErrBusy) {
			saved, lookupErr := s.store.Get(r.Context(), intent.ID)
			if lookupErr == nil && saved.Scope == s.adapter.Scope() && saved.IntentHash == hash {
				writeJSON(w, http.StatusOK, saved)
				return
			}
		}
		storageError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writeJSON(w, status, entry)
}

func (s server) get(w http.ResponseWriter, r *http.Request) {
	entry, err := s.readEntry(r)
	if err != nil {
		storageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

func (s server) submit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		SignedTransaction string `json:"signed_transaction_base64"`
	}
	if _, err := readJSON(w, r, &body); err != nil || body.SignedTransaction == "" {
		fail(w, http.StatusBadRequest, "invalid_signed_transaction")
		return
	}
	entry, err := s.readEntry(r)
	if err != nil {
		storageError(w, err)
		return
	}
	var plan Prepared
	if Decode(entry.Prepared, &plan) != nil {
		fail(w, http.StatusServiceUnavailable, "prepared_message_unavailable")
		return
	}
	signed, err := s.adapter.VerifySigned(plan, body.SignedTransaction)
	if err != nil || signed.SHA256 != Digest(signed.Payload) || signed.Signature == "" {
		fail(w, http.StatusBadRequest, "signed_message_mismatch")
		return
	}
	if entry.Status == journal.Prepared && plan.ExpiresAt.After(time.Now()) {
		if err := s.adapter.Recheck(r.Context(), plan); err != nil {
			s.venueAlert(w, r, "venue_preflight_refused", entry.ID, err)
			return
		}
	}
	entry, send, err := s.store.Begin(r.Context(), entry.ID, signed.SHA256, signed.Signature)
	if err != nil {
		storageError(w, err)
		return
	}
	if !send {
		writeJSON(w, http.StatusOK, entry)
		return
	}
	receipt, err := s.adapter.Broadcast(r.Context(), signed)
	// The attempted signature is already durable if the request times out.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
	defer cancel()
	switch {
	case err != nil || (!receipt.Rejected && receipt.OrderID == ""):
		entry, err = s.store.Record(ctx, entry.ID, signed.Signature, journal.Unknown, "")
	case receipt.Rejected:
		raw, _ := json.Marshal(Reconciliation{Signature: signed.Signature, Finalized: true, Failed: true})
		entry, err = s.store.Finalize(ctx, entry.ID, signed.Signature, journal.Failed, raw)
	default:
		entry, err = s.store.Record(ctx, entry.ID, signed.Signature, journal.Submitted, receipt.OrderID)
	}
	if err != nil {
		storageError(w, err)
		s.alert(ctx, "journal_write_failed_after_submission", r.PathValue("id"))
		return
	}
	writeJSON(w, http.StatusAccepted, entry)
	switch entry.Status {
	case journal.Unknown:
		s.alert(ctx, "submission_unknown", entry.ID)
	case journal.Failed:
		s.alert(ctx, "execution_failed", entry.ID)
	}
}

func (s server) reconcile(w http.ResponseWriter, r *http.Request) {
	entry, err := s.readEntry(r)
	if err != nil {
		storageError(w, err)
		return
	}
	if entry.Status == journal.Finalized || entry.Status == journal.Failed || entry.Signature == "" {
		writeJSON(w, http.StatusOK, entry)
		return
	}
	var plan Prepared
	if Decode(entry.Prepared, &plan) != nil {
		fail(w, http.StatusServiceUnavailable, "prepared_message_unavailable")
		return
	}
	evidence, err := s.adapter.Reconcile(r.Context(), plan, entry.Signature, entry.OrderID)
	if err != nil || evidence.Signature != entry.Signature {
		fail(w, http.StatusBadGateway, "venue_reconciliation_unavailable")
		s.alert(r.Context(), "venue_reconciliation_unavailable", entry.ID)
		return
	}
	if !evidence.Finalized || (!evidence.Failed && len(evidence.Fills) == 0) {
		writeJSON(w, http.StatusAccepted, entry)
		return
	}
	status := journal.Finalized
	if evidence.Failed {
		if len(evidence.Fills) != 0 {
			fail(w, http.StatusBadGateway, "invalid_venue_evidence")
			return
		}
		status = journal.Failed
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		fail(w, http.StatusBadGateway, "invalid_venue_evidence")
		return
	}
	entry, err = s.store.Finalize(r.Context(), entry.ID, entry.Signature, status, raw)
	if err != nil {
		storageError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
	if status == journal.Failed {
		s.alert(r.Context(), "execution_failed", entry.ID)
	}
}

func (s server) readEntry(r *http.Request) (journal.Entry, error) {
	id := r.PathValue("id")
	if !idPattern.MatchString(id) {
		return journal.Entry{}, journal.ErrInvalid
	}
	entry, err := s.store.Get(r.Context(), id)
	if err == nil && entry.Scope != s.adapter.Scope() {
		return journal.Entry{}, journal.ErrNotFound
	}
	return entry, err
}

func readJSON(w http.ResponseWriter, r *http.Request, out any) ([]byte, error) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		return nil, err
	}
	return raw, Decode(raw, out)
}

func storageError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, journal.ErrNotFound):
		fail(w, http.StatusNotFound, "intent_not_found")
	case errors.Is(err, journal.ErrConflict), errors.Is(err, journal.ErrBusy):
		fail(w, http.StatusConflict, "intent_conflict")
	case errors.Is(err, journal.ErrExpired):
		fail(w, http.StatusConflict, "intent_expired")
	case errors.Is(err, journal.ErrInvalid):
		fail(w, http.StatusBadRequest, "invalid_intent_state")
	default:
		fail(w, http.StatusServiceUnavailable, "journal_unavailable")
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
