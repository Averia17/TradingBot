// jupiter-owner-approval collects a detached owner-policy signature on localhost.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	_ "embed"
	"encoding/base64"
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
	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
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
	portfolio := flag.String("portfolio-settings", "", "optional settings file to identify the exact signed routes")
	manual := flag.Bool("manual", false, "review an owner policy for individually signed Phantom swaps")
	flag.Parse()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if flag.NArg() != 0 || *policyPath == "" || *output == "" || *authority == "" {
		flag.Usage()
		os.Exit(2)
	}
	if err := solana_balance.ConfigureXStockRegistry(os.Getenv); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := run(ctx, *policyPath, *authority, *output, *buy, *sell, *portfolio, *manual); err != nil {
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
	Budget        *jupiter_signing.AutomationBudget
	Automatic     bool
	Message       string
	MessageBase64 string
}

func readPolicy(path string, now time.Time, manual bool) ([]byte, jupiter_signing.OwnerPolicyDocument, error) {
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
	version := document.SchemaVersion
	validMode := (manual && !document.AllowAutomation && (version == "1" || version == "5")) ||
		(!manual && document.AllowAutomation && (version == "3" || version == "4" || version == "5"))
	if !validMode || jupiter_signing.ValidateOwnerPolicyDocument(document, now) != nil {
		return nil, document, errors.New("expected an active owner policy for the selected signing mode")
	}
	return raw, document, nil
}

func portfolioRouteLabels(path string, policy jupiter_signing.OwnerPolicyDocument) (map[string]string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("could not open portfolio settings")
	}
	defer file.Close()
	const limit = 256 << 10
	raw, err := io.ReadAll(io.LimitReader(file, limit+1))
	var settings struct {
		Version string `json:"schema_version"`
		Assets  []struct {
			Buy  jupiter_verify.RoutePolicy `json:"buy"`
			Sell jupiter_verify.RoutePolicy `json:"sell"`
		} `json:"assets"`
	}
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &settings) != nil || settings.Version != "2" ||
		len(settings.Assets) == 0 || len(settings.Assets)*2 != len(policy.Routes) {
		return nil, errors.New("portfolio settings must cover every owner policy route")
	}
	labels := make(map[string]string, len(policy.Routes))
	for _, asset := range settings.Assets {
		mint := asset.Buy.OutputMint
		symbol := solana_balance.XStockSymbol(mint)
		if symbol == "" || asset.Buy.Owner != policy.Owner || asset.Sell.Owner != policy.Owner ||
			asset.Sell.InputMint != mint || asset.Buy.InputMint != jupiter_autotrade.USDCMint ||
			asset.Buy.InputMint != asset.Sell.OutputMint {
			return nil, errors.New("portfolio route is not an exact USDC and admitted xStock pair")
		}
		buy, buyErr := jupiter_signing.RouteProfileSHA256(asset.Buy)
		sell, sellErr := jupiter_signing.RouteProfileSHA256(asset.Sell)
		if buyErr != nil || sellErr != nil {
			return nil, errors.New("could not fingerprint portfolio routes")
		}
		labels[buy] = "BUY · USDC → " + symbol
		labels[sell] = "SELL · " + symbol + " → USDC"
		for hash, profile := range map[string]*jupiter_verify.NVDAxCLMMProfile{buy: asset.Buy.NVDAxCLMM, sell: asset.Sell.NVDAxCLMM} {
			if profile != nil {
				if !profile.Venue.Supported() {
					return nil, errors.New("portfolio settings contain an unsupported route venue")
				}
				labels[hash] += " · " + profile.Venue.Label()
			}
		}
	}
	for _, route := range policy.Routes {
		if labels[route.ProfileSHA256] == "" {
			return nil, errors.New("portfolio route fingerprint does not match the owner policy")
		}
	}
	return labels, nil
}

func run(ctx context.Context, policyPath, authority, output, buy, sell, portfolio string, manual bool) error {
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
	canonical, policy, err := readPolicy(policyPath, time.Now(), manual)
	if err != nil {
		return err
	}
	if !manual && authority == policy.Owner {
		return errors.New("policy authority must be distinct from the trading wallet")
	}
	message := jupiter_signing.OwnerPolicyMessage(canonical)
	data := review{Authority: authority, Wallet: policy.Owner, ExpiresAt: policy.ExpiresAt.UTC().Format(time.RFC3339Nano), Budget: policy.AutomationBudget,
		Automatic: policy.AllowAutomation, Message: string(message), MessageBase64: base64.StdEncoding.EncodeToString(message)}
	if (buy == "") != (sell == "") || (buy != "" && (buy == sell || portfolio != "")) {
		return errors.New("BUY and SELL labels require two distinct profile hashes")
	}
	var labels map[string]string
	if portfolio != "" {
		labels, err = portfolioRouteLabels(portfolio, policy)
		if err != nil {
			return err
		}
	}
	for _, route := range policy.Routes {
		label := labels[route.ProfileSHA256]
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
