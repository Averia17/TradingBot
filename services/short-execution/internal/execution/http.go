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
}

func Handler(enabled bool, token string, adapter Adapter, store *journal.Store) (http.Handler, error) {
	if enabled && (len(token) < 32 || adapter == nil || store == nil) {
		return nil, errors.New("live shorts require an authenticated adapter and durable storage")
	}
	s := server{enabled: enabled, token: token, adapter: adapter, store: store}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("POST /v1/shorts", s.authorize(s.prepare))
	mux.HandleFunc("GET /v1/shorts/{id}", s.authorize(s.get))
	mux.HandleFunc("POST /v1/shorts/{id}/submit", s.authorize(s.submit))
	mux.HandleFunc("POST /v1/shorts/{id}/reconcile", s.authorize(s.reconcile))
	return mux, nil
}

func (s server) health(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"execution_mode": "live", "shorts_enabled": s.enabled})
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
	if intent.validate(time.Now()) != nil {
		fail(w, http.StatusBadRequest, "invalid_live_short_intent")
		return
	}
	candidate, err := s.adapter.Prepare(r.Context(), intent)
	if err != nil {
		fail(w, http.StatusUnprocessableEntity, "venue_preparation_refused")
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
			fail(w, http.StatusUnprocessableEntity, "venue_preflight_refused")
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
	status := journal.Submitted
	if err := s.adapter.Broadcast(r.Context(), signed); err != nil {
		status = journal.Unknown
	}
	// The attempted signature is already durable if the request times out.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
	defer cancel()
	entry, err = s.store.Record(ctx, entry.ID, signed.Signature, status)
	if err != nil {
		storageError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, entry)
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
	evidence, err := s.adapter.Reconcile(r.Context(), plan, entry.Signature)
	if err != nil || evidence.Signature != entry.Signature {
		fail(w, http.StatusBadGateway, "venue_reconciliation_unavailable")
		return
	}
	if !evidence.Finalized || (!evidence.Failed && !evidence.Expired && len(evidence.Fills) == 0) {
		writeJSON(w, http.StatusAccepted, entry)
		return
	}
	status := journal.Finalized
	if evidence.Failed || evidence.Expired {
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

func fail(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
