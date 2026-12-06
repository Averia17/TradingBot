package trading_api

import (
	"context"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"tradingbot/trading-api/internal/accounts"
	"tradingbot/trading-api/internal/contract"
	"tradingbot/trading-api/internal/jobs"
)

const PortfolioWatchlistPath = "/v1/research/portfolio-watchlist"

type watchlistStore interface {
	PortfolioWatchlist(context.Context, string) (jobs.Watchlist, error)
	ChangePortfolioWatchlist(context.Context, string, jobs.WatchlistChange) (jobs.Watchlist, string, error)
}

type watchlistResponse struct {
	SchemaVersion string `json:"schema_version"`
	Status        string `json:"status"`
	jobs.Watchlist
	More bool `json:"more,omitempty"`
}

type portfolioWatchlist struct {
	account string
	store   watchlistStore
	ledger  reportAccountReader
	catalog func(time.Time, string, bool) ([]jobs.WatchSecurity, error)
	collect PortfolioCollectionConfig
}

type PortfolioCollectionConfig struct {
	InputRef       string
	RegistryRef    string
	RegistrySHA256 string
	Targets        func(accounts.Account, []jobs.WatchSecurity, time.Time) ([]jobs.WatchSecurity, error)
}

func NewPortfolioWatchlistHandler(account, token string, store watchlistStore, ledger reportAccountReader,
	catalog func(time.Time, string, bool) ([]jobs.WatchSecurity, error), collect PortfolioCollectionConfig) (http.Handler, error) {
	if !jobUUID.MatchString(account) || !sha256Hex.MatchString(token) || store == nil || ledger == nil ||
		catalog == nil || collect.Targets == nil {
		return nil, errors.New("invalid portfolio watchlist configuration")
	}
	h := portfolioWatchlist{account, store, ledger, catalog, collect}
	auth := []byte("Bearer " + token)
	slots := make(chan struct{}, 2)
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+PortfolioWatchlistPath, h.list)
	mux.HandleFunc("POST "+PortfolioWatchlistPath, h.change)
	mux.HandleFunc("GET "+PortfolioWatchlistPath+"/available", h.available)
	mux.HandleFunc("GET "+PortfolioWatchlistPath+"/collection", h.collection)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if subtle.ConstantTimeCompare(auth, []byte(r.Header.Get("Authorization"))) != 1 {
			writeError(w, http.StatusUnauthorized, "watchlist_unauthorized")
			return
		}
		if r.URL.Path != PortfolioWatchlistPath+"/available" && (r.URL.RawQuery != "" || r.URL.ForceQuery) {
			writeError(w, http.StatusBadRequest, "invalid_watchlist_query")
			return
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			writeError(w, http.StatusServiceUnavailable, "watchlist_busy")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		mux.ServeHTTP(w, r.WithContext(ctx))
	}), nil
}

func (h portfolioWatchlist) collection(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	list, err := h.store.PortfolioWatchlist(ctx, h.account)
	if err != nil {
		writeWatchlistUnavailable(w, err)
		return
	}
	account, err := h.ledger.GetAccount(ctx, h.account)
	if err != nil || account.ID != h.account || account.Version < 1 {
		writeWatchlistUnavailable(w, errors.New("cannot read the configured paper account"))
		return
	}
	securities, err := h.collect.Targets(account, list.Securities, time.Now().UTC())
	if err != nil {
		writeWatchlistUnavailable(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		Version           string               `json:"schema_version"`
		WatchlistRevision int64                `json:"watchlist_revision"`
		AccountVersion    int64                `json:"account_version"`
		InputRef          string               `json:"input_ref"`
		Registry          manifest             `json:"identity_registry"`
		Securities        []jobs.WatchSecurity `json:"securities"`
	}{"1.0", list.Revision, account.Version, h.collect.InputRef,
		manifest{Ref: h.collect.RegistryRef, SHA256: h.collect.RegistrySHA256}, securities})
}

func (h portfolioWatchlist) list(w http.ResponseWriter, r *http.Request) {
	list, err := h.store.PortfolioWatchlist(r.Context(), h.account)
	if err != nil {
		writeWatchlistUnavailable(w, err)
		return
	}
	writeJSON(w, http.StatusOK, watchlistResponse{SchemaVersion: "1.0", Status: "ready", Watchlist: list})
}

func (h portfolioWatchlist) available(w http.ResponseWriter, r *http.Request) {
	params, err := url.ParseQuery(r.URL.RawQuery)
	prefix := params.Get("prefix")
	if err != nil || len(params) > 1 || (len(params) == 1 &&
		(len(params["prefix"]) != 1 || contract.CheckSymbols([]string{prefix}) != nil)) {
		writeError(w, http.StatusBadRequest, "invalid_watchlist_query")
		return
	}
	list, err := h.store.PortfolioWatchlist(r.Context(), h.account)
	if err != nil {
		writeWatchlistUnavailable(w, err)
		return
	}
	bindings, err := h.catalog(time.Now().UTC(), prefix, false)
	if err != nil {
		writeWatchlistUnavailable(w, err)
		return
	}
	available := make([]jobs.WatchSecurity, 0)
	for _, entry := range bindings {
		if slices.ContainsFunc(list.Securities, func(watched jobs.WatchSecurity) bool {
			return watched.Symbol == entry.Symbol || watched.SecurityID == entry.SecurityID
		}) {
			continue
		}
		available = append(available, entry)
		if len(available) > jobs.MaxPortfolioResearchTargets {
			break
		}
	}
	more := len(available) > jobs.MaxPortfolioResearchTargets
	list.Securities = available[:min(len(available), jobs.MaxPortfolioResearchTargets)]
	writeJSON(w, http.StatusOK, watchlistResponse{SchemaVersion: "1.0", Status: "available", Watchlist: list, More: more})
}

func (h portfolioWatchlist) change(w http.ResponseWriter, r *http.Request) {
	body, ok := readJSONBodyWithLimit(w, r, 1024)
	if !ok {
		return
	}
	var request struct {
		SchemaVersion string `json:"schema_version"`
		ID            string `json:"request_id"`
		Action        string `json:"action"`
		Symbol        string `json:"symbol"`
	}
	if contract.Decode(body, contract.PortfolioWatchlistChange, &request) != nil {
		writeError(w, http.StatusBadRequest, "invalid_watchlist_change")
		return
	}
	ctx := r.Context()
	change := jobs.WatchlistChange{RequestID: request.ID, Action: request.Action, Symbol: request.Symbol}
	list, status, err := h.store.ChangePortfolioWatchlist(ctx, h.account, change)
	if errors.Is(err, jobs.ErrNotFound) {
		bindings, catalogErr := h.catalog(time.Now().UTC(), request.Symbol, true)
		if catalogErr != nil {
			writeWatchlistUnavailable(w, catalogErr)
			return
		}
		if len(bindings) != 1 {
			writeError(w, http.StatusUnprocessableEntity, "security_unavailable")
			return
		}
		account, accountErr := h.ledger.GetAccount(ctx, h.account)
		if accountErr != nil || account.ID != h.account {
			writeWatchlistUnavailable(w, errors.New("cannot read the configured paper account"))
			return
		}
		change.SecurityID = bindings[0].SecurityID
		change.Capacity = jobs.MaxPortfolioResearchTargets - len(account.Positions)
		list, status, err = h.store.ChangePortfolioWatchlist(ctx, h.account, change)
	}
	switch {
	case errors.Is(err, jobs.ErrConflict):
		writeError(w, http.StatusConflict, "watchlist_conflict")
	case errors.Is(err, jobs.ErrWatchlistFull):
		writeError(w, http.StatusConflict, "watchlist_full")
	case err != nil:
		writeWatchlistUnavailable(w, err)
	default:
		writeJSON(w, http.StatusOK, watchlistResponse{SchemaVersion: "1.0", Status: status, Watchlist: list})
	}
}

func writeWatchlistUnavailable(w http.ResponseWriter, err error) {
	slog.Warn("portfolio watchlist unavailable", "error", err)
	writeError(w, http.StatusServiceUnavailable, "watchlist_unavailable")
}
