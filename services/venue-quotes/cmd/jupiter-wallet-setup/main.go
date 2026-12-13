// jupiter-wallet-setup prepares unsigned setup transactions for Phantom.
package main

import (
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
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	solana "github.com/solana-foundation/solana-go/v2"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/jupiter_verify"
	"tradingbot/venue-quotes/internal/jupiter_wallet_setup"
	"tradingbot/venue-quotes/internal/secret_file"
	"tradingbot/venue-quotes/internal/solana_balance"
)

//go:embed setup.html
var page string

//go:embed setup.js
var clientScript string

type assetRoutes struct {
	Buy  jupiter_verify.RoutePolicy `json:"buy"`
	Sell jupiter_verify.RoutePolicy `json:"sell"`
}

type setup struct {
	Payer, Owner, ApprovalURL string
	SetupOnly                 bool
	Symbols                   []string
	accounts                  []jupiter_wallet_setup.Account
	routes                    []assetRoutes
	policy, signature         string
	ownerChain, payerChain    *solana_balance.Client
}

func main() {
	config := flag.String("settings", "", "reviewed portfolio settings")
	owner := flag.String("owner", "", "trading wallet for xStock account setup only")
	mints := flag.String("mints", "", "comma-separated xStock mints for account setup only")
	payer := flag.String("payer", "", "Phantom account paying for setup")
	policy := flag.String("policy", "", "canonical owner policy")
	signature := flag.String("signature", "", "detached Phantom policy signature")
	approval := flag.String("approval-url", "", "loopback owner-policy page")
	flag.Parse()
	if flag.NArg() != 0 || *payer == "" {
		flag.Usage()
		os.Exit(2)
	}
	s, err := readSetup(*config, *payer, *policy, *signature, *approval, *owner, *mints)
	if err == nil {
		err = serve(s)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func readSetup(config, payer, policy, signature, approvalURL, owner, mintList string) (setup, error) {
	if !solana_balance.ValidAddress(payer) {
		return setup{}, errors.New("invalid setup payer")
	}
	if owner != "" || mintList != "" {
		if config != "" || policy != "" || signature != "" || approvalURL != "" ||
			!solana_balance.ValidAddress(owner) || owner == payer {
			return setup{}, errors.New("xStock account setup requires a distinct owner and no trading policy flags")
		}
		accounts, err := jupiter_wallet_setup.SetupOnlyAccounts(strings.Split(mintList, ","))
		if err != nil {
			return setup{}, err
		}
		symbols := make([]string, 0, len(accounts))
		for _, account := range accounts {
			symbols = append(symbols, jupiter_wallet_setup.SetupOnlySymbol(account.Mint.String()))
		}
		return setup{Payer: payer, Owner: owner, SetupOnly: true, Symbols: symbols, accounts: accounts}, nil
	}
	if config == "" || policy == "" || signature == "" {
		return setup{}, errors.New("portfolio setup requires settings and a signed trading policy")
	}
	var settings struct {
		Version string        `json:"schema_version"`
		Owner   string        `json:"owner"`
		Assets  []assetRoutes `json:"assets"`
	}
	raw, err := readFile(config, 256<<10)
	if err != nil || json.Unmarshal(raw, &settings) != nil || settings.Version != "2" ||
		!solana_balance.ValidAddress(settings.Owner) || settings.Owner == payer {
		return setup{}, errors.New("invalid wallet setup settings")
	}
	mints := make([]string, 0, len(settings.Assets))
	for _, asset := range settings.Assets {
		if asset.Buy.Owner != settings.Owner || asset.Sell.Owner != settings.Owner || asset.Buy.OutputMint != asset.Sell.InputMint {
			return setup{}, errors.New("portfolio routes do not match the setup wallet")
		}
		mints = append(mints, asset.Buy.OutputMint)
	}
	accounts, err := jupiter_wallet_setup.Accounts(mints)
	if err != nil {
		return setup{}, err
	}
	return setup{Payer: payer, Owner: settings.Owner, ApprovalURL: approvalURL,
		accounts: accounts, routes: settings.Assets, policy: policy, signature: signature}, nil
}

func serve(s setup) error {
	rpcURL, err := secret_file.Value(os.Getenv, "TRADINGBOT_SOLANA_RPC_URL")
	if err != nil {
		return err
	}
	ownerChain, err := solana_balance.New(rpcURL, s.Owner, 0)
	if err != nil {
		return err
	}
	defer ownerChain.CloseIdleConnections()
	payerChain, err := solana_balance.New(rpcURL, s.Payer, 0)
	if err != nil {
		return err
	}
	defer payerChain.CloseIdleConnections()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer listener.Close()
	s.ownerChain, s.payerChain = ownerChain, payerChain
	html, err := template.New("setup").Parse(page)
	if err != nil {
		return err
	}
	host := listener.Addr().String()
	server := http.Server{
		Handler: s.handler(host, html), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 6 * time.Second,
		WriteTimeout: 20 * time.Second, IdleTimeout: 15 * time.Second, MaxHeaderBytes: 8 << 10,
	}
	fmt.Println("http://" + host + "/")
	return server.Serve(listener)
}

func readFile(path string, limit int64) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, errors.New("invalid wallet setup file")
	}
	return io.ReadAll(io.LimitReader(file, limit+1))
}

func (s setup) approved() bool {
	raw, err := readFile(s.policy, 16<<10)
	if err != nil {
		return false
	}
	detached, err := readFile(s.signature, 100)
	if err != nil {
		return false
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(string(detached))
	if err != nil {
		return false
	}
	payer := solana.MustPublicKeyFromBase58(s.Payer)
	policy, err := jupiter_signing.VerifyOwnerPolicy(raw, sig, ed25519.PublicKey(payer[:]), time.Now())
	if err != nil || policy.Owner() != s.Owner {
		return false
	}
	for _, route := range s.routes {
		if !policy.AllowsAutomationRoute(route.Buy) || !policy.AllowsAutomationRoute(route.Sell) {
			return false
		}
	}
	return true
}

type progress struct {
	Approved          bool   `json:"approved"`
	WalletLamports    string `json:"wallet_lamports"`
	RequiredLamports  string `json:"required_lamports"`
	RemainingAccounts int    `json:"remaining_accounts"`
	TotalAccounts     int    `json:"total_accounts"`
	Transaction       string `json:"transaction,omitempty"`
}

func (s setup) inspect(ctx context.Context) (progress, []jupiter_wallet_setup.Account, error) {
	out := progress{Approved: s.SetupOnly || s.approved(), TotalAccounts: len(s.accounts), RequiredLamports: "0"}
	payerSnapshot, err := s.payerChain.Balances(ctx, true)
	if err != nil {
		return out, nil, err
	}
	out.WalletLamports = payerSnapshot.Native.AmountLamports
	snapshot, err := s.ownerChain.Balances(ctx, true)
	if err != nil {
		return out, nil, err
	}
	owner := solana.MustPublicKeyFromBase58(s.Owner)
	present := make(map[string]solana_balance.TokenAccount)
	for _, group := range snapshot.TokenPrograms {
		for _, account := range group.Accounts {
			present[account.Address] = account
		}
	}
	missing := make([]jupiter_wallet_setup.Account, 0, len(s.accounts))
	for _, account := range s.accounts {
		address, _, err := solana.FindAssociatedTokenAddressWithProgram(owner, account.Mint, account.Program)
		if err != nil {
			return out, nil, err
		}
		state, found := present[address.String()]
		if !found {
			missing = append(missing, account)
		} else if state.Mint != account.Mint.String() || state.State != "initialized" {
			return out, nil, errors.New("canonical token account has unexpected mint or state")
		}
	}
	out.RemainingAccounts = len(missing)
	if len(missing) > 0 {
		if s.SetupOnly {
			// The registered xStock ATAs use 179 bytes with their Token-2022 extensions.
			rent, err := s.ownerChain.MinimumBalanceForRentExemption(ctx, 179)
			if err != nil {
				return out, nil, err
			}
			batches := (len(missing) + jupiter_wallet_setup.BatchSize - 1) / jupiter_wallet_setup.BatchSize
			out.RequiredLamports = strconv.FormatUint(uint64(len(missing))*rent+uint64(batches)*5_000, 10)
		} else {
			out.RequiredLamports = strconv.FormatUint(uint64(len(missing))*1_559_560+2_000_000+35_000, 10)
		}
	}
	return out, missing, nil
}

func (s setup) handler(host string, html *template.Template) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		if r.Host != host || r.URL.RawQuery != "" {
			http.Error(w, "Unexpected setup host", http.StatusBadRequest)
			return
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_ = html.Execute(w, s)
			return
		case r.Method == http.MethodGet && r.URL.Path == "/setup.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = io.WriteString(w, clientScript)
			return
		case r.Method == http.MethodPost && r.URL.Path == "/draft":
			if r.Header.Get("Origin") != "http://"+host || r.ContentLength != 0 {
				http.Error(w, "Unexpected setup request", http.StatusForbidden)
				return
			}
		case r.Method == http.MethodGet && r.URL.Path == "/status":
		default:
			http.NotFound(w, r)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		out, missing, err := s.inspect(ctx)
		if err != nil {
			http.Error(w, "Не удалось получить подтверждённое состояние Solana.", http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/draft" && !s.addDraft(ctx, w, &out, missing) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}
}

func (s setup) addDraft(ctx context.Context, w http.ResponseWriter, out *progress, missing []jupiter_wallet_setup.Account) bool {
	if !out.Approved {
		http.Error(w, "Сначала подпиши торговую политику в Phantom.", http.StatusConflict)
		return false
	}
	if len(missing) == 0 {
		return true
	}
	balance, err := strconv.ParseUint(out.WalletLamports, 10, 64)
	required, requiredErr := strconv.ParseUint(out.RequiredLamports, 10, 64)
	if err != nil || requiredErr != nil || balance < required {
		http.Error(w, "В Phantom недостаточно SOL для открытия счетов.", http.StatusConflict)
		return false
	}
	hash, _, err := s.ownerChain.LatestBlockhash(ctx)
	if err == nil {
		out.Transaction, err = jupiter_wallet_setup.DraftTransaction(solana.MustPublicKeyFromBase58(s.Payer),
			solana.MustPublicKeyFromBase58(s.Owner), missing[:min(len(missing), jupiter_wallet_setup.BatchSize)], hash)
	}
	if err != nil {
		http.Error(w, "Не удалось подготовить транзакцию Solana.", http.StatusServiceUnavailable)
		return false
	}
	return true
}
