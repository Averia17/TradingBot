package jupiter_phantom

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
)

//go:embed web
var web embed.FS

const sessionCookie = "tradingbot_phantom"
const maxBrowserRequest = 4 << 10

type WalletRun interface {
	State(context.Context) (State, error)
	Prepare(context.Context, string) (WalletRequest, error)
	Complete(context.Context, string) (State, error)
	Reconcile(context.Context) (State, error)
}

func NewHandler(run WalletRun, host string) (http.Handler, error) {
	if run == nil {
		return nil, errors.New("Phantom page requires a trading run")
	}
	return newHandler(host, "", nil, run.State, run)
}

// NewPrivateReviewHandler expects a loopback reverse proxy terminating HTTPS.
// The proxy preserves the review Host and HTTP Basic credentials.
func NewPrivateReviewHandler(run WalletRun, listener, publicOrigin, passwordDigest string) (http.Handler, error) {
	if run == nil {
		return nil, errors.New("Phantom page requires a trading run")
	}
	origin, err := url.Parse(publicOrigin)
	if err != nil || origin.Scheme != "https" || origin.Hostname() == "" || origin.User != nil ||
		origin.Path != "" || origin.ForceQuery || origin.RawQuery != "" || strings.Contains(publicOrigin, "#") {
		return nil, errors.New("private Phantom review requires an explicit HTTPS origin")
	}
	digest, err := hex.DecodeString(passwordDigest)
	if err != nil || len(digest) != sha256.Size {
		return nil, errors.New("private Phantom review requires a SHA-256 password digest")
	}
	return newHandler(listener, publicOrigin, digest, run.State, run)
}

func NewPreflightHandler(owner, host string) (http.Handler, error) {
	key, err := solana.PublicKeyFromBase58(owner)
	if err != nil || key.IsZero() || key.String() != owner {
		return nil, errors.New("invalid Solana wallet address for Phantom preflight")
	}
	return newHandler(host, "", nil, func(context.Context) (State, error) {
		return State{Owner: owner, Phase: "preflight"}, nil
	}, nil)
}

func newHandler(listener, publicOrigin string, passwordDigest []byte, state func(context.Context) (State, error), run WalletRun) (http.Handler, error) {
	address, port, err := net.SplitHostPort(listener)
	if err != nil || port == "" || !net.ParseIP(address).IsLoopback() {
		return nil, errors.New("Phantom page requires a numeric loopback listener")
	}
	var secret [32]byte
	rand.Read(secret[:])
	session := hex.EncodeToString(secret[:])
	host, origin := listener, "http://"+listener
	private := publicOrigin != ""
	if private {
		origin = publicOrigin
		host = strings.TrimPrefix(publicOrigin, "https://")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: session, Path: "/", HttpOnly: true,
			Secure: private, SameSite: http.SameSiteStrictMode})
		http.ServeFileFS(w, r, web, "web/index.html")
	})
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, web, "web/app.js")
	})
	mux.HandleFunc("GET /styles.css", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFileFS(w, r, web, "web/styles.css")
	})
	api := func(handler http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			cookie, err := r.Cookie(sessionCookie)
			if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(session)) != 1 ||
				(r.Method == http.MethodPost && r.Header.Get("Origin") != origin) || r.URL.RawQuery != "" {
				writeBrowserError(w, http.StatusForbidden, "Открой локальную страницу TradingBot.")
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
			defer cancel()
			handler(w, r.WithContext(ctx))
		}
	}
	mux.HandleFunc("GET /api/state", api(func(w http.ResponseWriter, r *http.Request) {
		value, err := state(r.Context())
		writeBrowserResult(w, value, err)
	}))
	if run != nil {
		mux.HandleFunc("POST /api/prepare", api(func(w http.ResponseWriter, r *http.Request) {
			var input struct {
				Owner string `json:"owner"`
			}
			if !readBrowserRequest(w, r, &input) || input.Owner == "" {
				writeBrowserError(w, http.StatusBadRequest, "Не указан кошелёк Phantom.")
				return
			}
			value, err := run.Prepare(r.Context(), input.Owner)
			writeBrowserResult(w, value, err)
		}))
		mux.HandleFunc("POST /api/complete", api(func(w http.ResponseWriter, r *http.Request) {
			var input struct {
				SignedTransaction string `json:"signed_transaction_base64"`
			}
			if !readBrowserRequest(w, r, &input) || input.SignedTransaction == "" {
				writeBrowserError(w, http.StatusBadRequest, "Нет подписанной транзакции Phantom.")
				return
			}
			value, err := run.Complete(r.Context(), input.SignedTransaction)
			writeBrowserResult(w, value, err)
		}))
		mux.HandleFunc("POST /api/reconcile", api(func(w http.ResponseWriter, r *http.Request) {
			if !readBrowserRequest(w, r, &struct{}{}) {
				writeBrowserError(w, http.StatusBadRequest, "Неверный запрос сверки.")
				return
			}
			value, err := run.Reconcile(r.Context())
			writeBrowserResult(w, value, err)
		}))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; connect-src 'self'; frame-ancestors 'none'; form-action 'none'; base-uri 'none'")
		if r.Host != host {
			http.Error(w, "unexpected host", http.StatusBadRequest)
			return
		}
		if private {
			user, password, ok := r.BasicAuth()
			digest := sha256.Sum256([]byte(password))
			if !ok || user != "tradingbot" || subtle.ConstantTimeCompare(digest[:], passwordDigest) != 1 {
				w.Header().Set("WWW-Authenticate", `Basic realm="TradingBot review", charset="UTF-8"`)
				http.Error(w, "authentication required", http.StatusUnauthorized)
				return
			}
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func readBrowserRequest(w http.ResponseWriter, r *http.Request, destination any) bool {
	if kind, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || kind != "application/json" {
		return false
	}
	reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBrowserRequest))
	reader.DisallowUnknownFields()
	return reader.Decode(destination) == nil && reader.Decode(new(json.RawMessage)) == io.EOF
}

func writeBrowserResult(w http.ResponseWriter, value any, err error) {
	switch {
	case err == nil:
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(value)
	case errors.Is(err, ErrWallet):
		writeBrowserError(w, http.StatusConflict, "В Phantom выбран другой Solana-адрес.")
	case errors.Is(err, ErrWalletAccounts):
		writeBrowserError(w, http.StatusConflict, "Проверь токен-счета, сумму обмена и остаток SOL.")
	case errors.Is(err, ErrStage):
		writeBrowserError(w, http.StatusConflict, "Проверь текущее состояние сделки.")
	default:
		writeBrowserError(w, http.StatusUnprocessableEntity, "Операция не подтверждена. Проверь состояние сделки.")
	}
}

func writeBrowserError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}
