// jupiter-owner-approval collects a detached owner-policy signature on localhost.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const policyLimit = 16 << 10

//go:embed review.html
var reviewHTML string

//go:embed approval.js
var approvalJS string

//go:embed review.css
var reviewCSS string

var reviewTemplate = template.Must(template.New("review").Parse(reviewHTML))

func main() {
	policyPath := flag.String("policy", "", "canonical unsigned owner-policy JSON file")
	authority := flag.String("authority", "", "pinned Phantom Solana address")
	output := flag.String("signature", "", "new file for the detached Base64 signature")
	buy := flag.String("buy-profile", "", "optional BUY profile SHA-256")
	sell := flag.String("sell-profile", "", "optional SELL profile SHA-256")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if flag.NArg() != 0 || *policyPath == "" || *output == "" || *authority == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(ctx, *policyPath, *authority, *output, *buy, *sell); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type routeReview struct {
	jupiter_signing.RouteLimits
	Label string
}

type review struct {
	Authority     string
	Wallet        string
	ExpiresAt     string
	Routes        []routeReview
	Message       string
	MessageBase64 string
}

func readPolicy(path string, now time.Time) ([]byte, jupiter_signing.OwnerPolicyDocument, error) {
	var document jupiter_signing.OwnerPolicyDocument
	file, err := os.Open(path)
	if err != nil {
		return nil, document, errors.New("could not open owner policy")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > policyLimit {
		return nil, document, errors.New("invalid owner policy file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, policyLimit+1))
	if err != nil || len(raw) > policyLimit || json.Unmarshal(raw, &document) != nil {
		return nil, document, errors.New("could not read owner-policy JSON")
	}
	canonical, err := json.Marshal(document)
	if err != nil || !bytes.Equal(canonical, raw) {
		return nil, document, errors.New("owner policy is not canonical JSON")
	}
	if document.SchemaVersion != "2" || !document.AllowAutomation || !solana_balance.ValidAddress(document.Owner) ||
		!now.Before(document.ExpiresAt) || len(document.Routes) == 0 || len(document.Routes) > 32 {
		return nil, document, errors.New("expected an active automation owner policy v2 draft")
	}
	seen := make(map[string]bool, len(document.Routes))
	for _, route := range document.Routes {
		hash, err := hex.DecodeString(route.ProfileSHA256)
		if err != nil || len(hash) != 32 || hex.EncodeToString(hash) != route.ProfileSHA256 ||
			seen[route.ProfileSHA256] || route.MaximumSlippageBPS > 10_000 {
			return nil, document, errors.New("invalid or duplicate owner-policy route")
		}
		seen[route.ProfileSHA256] = true
		for _, amount := range [...]string{route.MaximumInputAmount, route.MinimumOutputNumerator, route.MinimumOutputDenominator, route.MaximumFeeLamports} {
			if _, ok := quotes.PositiveAmount(amount); !ok {
				return nil, document, errors.New("invalid raw amount in an owner-policy route")
			}
		}
	}
	return raw, document, nil
}

func run(ctx context.Context, policyPath, authority, output, buy, sell string) error {
	if _, err := os.Lstat(output); !errors.Is(err, os.ErrNotExist) {
		return errors.New("signature output must be a new file")
	}
	public, err := solana.PublicKeyFromBase58(authority)
	if err != nil || public.String() != authority {
		return errors.New("invalid pinned Phantom address")
	}
	authorityBase64 := base64.StdEncoding.EncodeToString(public[:])
	key, err := jupiter_execution.DecodeApprovalPublicKey(authorityBase64)
	if err != nil {
		return errors.New("invalid pinned Phantom signing key")
	}
	canonical, policy, err := readPolicy(policyPath, time.Now())
	if err != nil {
		return err
	}
	if authority == policy.Owner {
		return errors.New("policy authority must be distinct from the trading wallet")
	}
	message := jupiter_signing.OwnerPolicyMessage(canonical)
	data := review{Authority: authority, Wallet: policy.Owner, ExpiresAt: policy.ExpiresAt.UTC().Format(time.RFC3339Nano),
		Message: string(message), MessageBase64: base64.StdEncoding.EncodeToString(message)}
	if (buy == "") != (sell == "") || (buy != "" && buy == sell) {
		return errors.New("BUY and SELL labels require two distinct profile hashes")
	}
	for _, route := range policy.Routes {
		var label string
		switch route.ProfileSHA256 {
		case buy:
			label = "BUY · USDC → NVDAx"
			buy = ""
		case sell:
			label = "SELL · NVDAx → USDC"
			sell = ""
		}
		data.Routes = append(data.Routes, routeReview{RouteLimits: route, Label: label})
	}
	if buy != "" || sell != "" {
		return errors.New("BUY and SELL hashes must identify routes in the policy")
	}
	var page bytes.Buffer
	if err := reviewTemplate.Execute(&page, data); err != nil {
		return err
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("open loopback listener: %w", err)
	}
	defer listener.Close()
	saved := make(chan struct{})
	host := listener.Addr().String()
	server := &http.Server{Handler: approvalHandler(host, page.Bytes(), canonical, key, output, saved),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
		IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8 << 10}
	if err := json.NewEncoder(os.Stdout).Encode(map[string]string{"url": "http://" + host + "/", "authority_base64": authorityBase64}); err != nil {
		return err
	}
	stopped := make(chan error, 1)
	go func() { stopped <- server.Serve(listener) }()
	expiry := time.NewTimer(time.Until(policy.ExpiresAt))
	defer expiry.Stop()
	select {
	case <-saved:
	case <-ctx.Done():
	case <-expiry.C:
	case err := <-stopped:
		return err
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil {
		return err
	}
	select {
	case <-saved:
		return json.NewEncoder(os.Stdout).Encode(map[string]string{"status": "signature_saved"})
	default:
		return errors.New("owner approval ended before a signature was saved")
	}
}

func approvalHandler(host string, page, canonical []byte, authority ed25519.PublicKey, output string, saved chan<- struct{}) http.HandlerFunc {
	var mu sync.Mutex
	completed := false
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if r.Host != host || r.URL.RawQuery != "" || r.URL.ForceQuery {
			http.Error(w, "invalid approval host or URL", http.StatusBadRequest)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(page)
		case r.Method == http.MethodGet && r.URL.Path == "/approval.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = io.WriteString(w, approvalJS)
		case r.Method == http.MethodGet && r.URL.Path == "/review.css":
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			_, _ = io.WriteString(w, reviewCSS)
		case r.Method == http.MethodPost && r.URL.Path == "/signature":
			acceptSignature(w, r, host, canonical, authority, func(signature []byte) error {
				mu.Lock()
				defer mu.Unlock()
				if completed {
					return os.ErrExist
				}
				if err := writeSignature(output, signature); err != nil {
					return err
				}
				completed = true
				close(saved)
				return nil
			})
		default:
			http.NotFound(w, r)
		}
	}
}

func acceptSignature(w http.ResponseWriter, r *http.Request, host string, canonical []byte, authority ed25519.PublicKey, save func([]byte) error) {
	if origin := r.Header.Values("Origin"); len(origin) != 1 || origin[0] != "http://"+host {
		http.Error(w, "invalid approval origin", http.StatusForbidden)
		return
	}
	contentType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if contentType != "text/plain" || r.Header.Get("Content-Encoding") != "" {
		http.Error(w, "expected a Base64 signature as plain text", http.StatusUnsupportedMediaType)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, int64(base64.StdEncoding.EncodedLen(ed25519.SignatureSize)))
	encoded, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "invalid signature size", http.StatusBadRequest)
		return
	}
	signature, err := base64.StdEncoding.Strict().DecodeString(string(encoded))
	if err != nil || len(signature) != ed25519.SignatureSize || base64.StdEncoding.EncodeToString(signature) != string(encoded) {
		http.Error(w, "invalid Base64 signature", http.StatusBadRequest)
		return
	}
	if _, err := jupiter_signing.VerifyOwnerPolicy(canonical, signature, authority, time.Now()); err != nil {
		http.Error(w, "signature or owner policy verification failed", http.StatusUnprocessableEntity)
		return
	}
	if err := save(encoded); err != nil {
		if errors.Is(err, os.ErrExist) {
			http.Error(w, "signature output already exists", http.StatusConflict)
			return
		}
		http.Error(w, "could not persist the verified signature", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeSignature(output string, encoded []byte) error {
	file, err := os.OpenFile(output, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	created, _ := file.Stat()
	_, writeErr := file.Write(encoded)
	err = errors.Join(writeErr, file.Sync(), file.Close())
	if err != nil && created != nil {
		if current, statErr := os.Lstat(output); statErr == nil && os.SameFile(created, current) {
			_ = os.Remove(output)
		}
	}
	return err
}
