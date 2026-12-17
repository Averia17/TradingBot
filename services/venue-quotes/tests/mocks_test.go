package tests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"tradingbot/venue-quotes/internal/jupiter_signing"
)

const (
	fixtureOwner     = "83astBRguLMdt2h5U1Tpdq5tjFoJ6noeGwaY3mDLVcri"
	fixtureAccount   = "2PdyH9JcMTZ8818G7cnDdaGPvDS52aHs35PtQcMVsbE7"
	fixtureSignature = "4cdd1oX7cfVALfr26tP52BZ6cSzrgnNGtYD7BFhm6FFeZV5sPTnRvg6NRn8yC6DbEikXcrNChBM5vVJnTgKhGhVu"
	largestAmount    = "18446744073709551615"
	tokenProgram     = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	token2022        = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
)

type reservationBridgeSource struct {
	reservation jupiter_signing.Reservation
}

func (source reservationBridgeSource) ActiveSwap(_ context.Context, intent, reservation string) (jupiter_signing.Reservation, error) {
	if source.reservation.IntentID != intent || source.reservation.ReservationID != reservation {
		return jupiter_signing.Reservation{}, jupiter_signing.ErrReservation
	}
	return source.reservation, nil
}

func (source reservationBridgeSource) FenceSignedSwap(_ context.Context, reservation jupiter_signing.Reservation, _ jupiter_signing.SignedBinding) error {
	if !reflect.DeepEqual(reservation, source.reservation) {
		return jupiter_signing.ErrReservation
	}
	return nil
}

type fixtureTransport struct {
	origin    string
	local     *url.URL
	transport *http.Transport
}

func newFixtureTransport(t *testing.T, origin string, server *httptest.Server) fixtureTransport {
	t.Helper()
	local, err := url.Parse(server.URL)
	if err != nil || local.Scheme != "http" || !numericLoopback(local) {
		t.Fatal("provider fixture requires a numeric loopback listener")
	}
	transport := &http.Transport{
		MaxResponseHeaderBytes: 16 << 10,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			if address != local.Host {
				return nil, errors.New("provider transport refuses non-fixture traffic")
			}
			return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, address)
		},
	}
	t.Cleanup(transport.CloseIdleConnections)
	return fixtureTransport{origin: origin, local: local, transport: transport}
}

func (transport fixtureTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" || request.URL.Host != transport.origin ||
		request.URL.User != nil || request.URL.Fragment != "" || request.URL.Opaque != "" {
		return nil, errors.New("unexpected provider origin")
	}
	forward := request.Clone(request.Context())
	forward.URL.Scheme, forward.URL.Host = transport.local.Scheme, transport.local.Host
	forward.Host = transport.local.Host
	return transport.transport.RoundTrip(forward)
}

func providerResponse(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

func noProviderCalls(t *testing.T) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected provider request %s %s", r.Method, r.URL.RequestURI())
		w.WriteHeader(http.StatusBadGateway)
	}
}

func quoteResult(input, output, amount, out, minimum string) string {
	return fmt.Sprintf(`{"inputMint":%q,"outputMint":%q,"inAmount":%q,"outAmount":%q,"otherAmountThreshold":%q,"swapMode":"ExactIn","router":"metis","requestId":"test-order"}`, input, output, amount, out, minimum)
}

func mockQuote(t *testing.T, input, output, amount, out, minimum string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/swap/v2/order" || len(query) != 3 ||
			query.Get("inputMint") != input || query.Get("outputMint") != output || query.Get("amount") != amount ||
			r.Header.Get("x-api-key") != fixtureAPIKey {
			t.Errorf("unexpected Jupiter quote request %s %s", r.Method, r.URL.RequestURI())
		}
		fmt.Fprint(w, quoteResult(input, output, amount, out, minimum))
	}
}

func mockJupiterZQuote(t *testing.T, input, output, amount, out, router string) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/swap/v2/order" || len(query) != 4 ||
			query.Get("inputMint") != input || query.Get("outputMint") != output || query.Get("amount") != amount ||
			query.Get("excludeRouters") != "metis,dflow,okx" || r.Header.Get("x-api-key") != fixtureAPIKey {
			t.Errorf("unexpected JupiterZ quote request %s %s", r.Method, r.URL.RequestURI())
		}
		body := strings.Replace(quoteResult(input, output, amount, out, out), `"router":"metis"`, `"router":"`+router+`"`, 1)
		fmt.Fprint(w, body)
	}
}

func mockPreparedSwap(t *testing.T, input, output string, gasless bool) http.HandlerFunc {
	t.Helper()
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.Method != http.MethodGet || r.URL.Path != "/swap/v2/order" || len(query) != 8 ||
			query.Get("inputMint") != input || query.Get("outputMint") != output || query.Get("amount") != "100000000" ||
			query.Get("taker") != fixtureOwner || query.Get("swapMode") != "ExactIn" || query.Get("slippageBps") != "50" ||
			query.Get("excludeRouters") != "jupiterz,dflow,okx" || query.Get("maxSupportedTransactionVersion") != "0" {
			t.Errorf("unexpected Jupiter prepare request %s %s", r.Method, r.URL.RequestURI())
		}
		fmt.Fprint(w, strings.TrimSuffix(quoteResult(input, output, "100000000", "67800123", "67500000"), "}"))
		fmt.Fprintf(w, `,"taker":%q,"transaction":"AQIDBA==","slippageBps":50,"transactionVersion":0,"lastValidBlockHeight":"312345678","gasless":%t,"signatureFeePayer":%q,"prioritizationFeePayer":%q,"signatureFeeLamports":5000,"prioritizationFeeLamports":9007199254740993,"rentFeeLamports":0}`, fixtureOwner, gasless, fixtureOwner, fixtureOwner)
	}
}

func balanceResult(t *testing.T, method string, params []json.RawMessage) string {
	t.Helper()
	switch {
	case method == "getBalance" && len(params) == 2 && string(params[0]) == fmt.Sprintf("%q", fixtureOwner) &&
		string(params[1]) == `{"commitment":"finalized"}`:
		return `{"context":{"slot":11},"value":` + largestAmount + `}`
	case method == "getTokenAccountsByOwner" && len(params) == 3 && string(params[0]) == fmt.Sprintf("%q", fixtureOwner) &&
		string(params[2]) == `{"commitment":"finalized","encoding":"jsonParsed"}`:
		switch string(params[1]) {
		case `{"programId":"` + tokenProgram + `"}`:
			return fmt.Sprintf(`{"context":{"slot":12},"value":[{"pubkey":%q,"account":{"owner":%q,"executable":false,"data":{"program":"spl-token","parsed":{"type":"account","info":{"owner":%q,"mint":%q,"state":"frozen","tokenAmount":{"amount":%q,"decimals":6}}}}}}]}`, fixtureAccount, tokenProgram, fixtureOwner, usdcMint, largestAmount)
		case `{"programId":"` + token2022 + `"}`:
			return `{"context":{"slot":13},"value":[]}`
		}
	}
	t.Errorf("unexpected balance RPC %s %s", method, params)
	return ""
}

func transactionStatusResult(t *testing.T, status, txError string) func(*http.Request, string, []json.RawMessage) string {
	t.Helper()
	return func(_ *http.Request, method string, params []json.RawMessage) string {
		switch {
		case method == "getSignatureStatuses" && len(params) == 2 && string(params[0]) == `["`+fixtureSignature+`"]` &&
			string(params[1]) == `{"searchTransactionHistory":true}`:
			return `{"context":{"slot":45},"value":[` + status + `]}`
		case method == "getTransaction" && txError != "" && len(params) == 2 && string(params[0]) == fmt.Sprintf("%q", fixtureSignature):
			return fmt.Sprintf(`{"slot":44,"version":0,"transaction":{"signatures":[%q]},"meta":{"err":%s,"fee":%s}}`, fixtureSignature, txError, largestAmount)
		default:
			t.Errorf("unexpected transaction status RPC %s %s", method, params)
			return ""
		}
	}
}

func mockRPC(t *testing.T, respond func(*http.Request, string, []json.RawMessage) string) *httptest.Server {
	t.Helper()
	return startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     uint64            `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&request) != nil || request.Method == "" {
			t.Error("invalid outgoing Solana RPC request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if request.Method == "getGenesisHash" {
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%q}`, request.ID, mainnetGenesis)
			return
		}
		data := respond(r, request.Method, request.Params)
		if data == "" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":%s}`, request.ID, data)
	}))
}
