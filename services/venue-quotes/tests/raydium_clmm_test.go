package tests

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"testing"

	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/jupiter"
	"tradingbot/venue-quotes/internal/quotes"
	"tradingbot/venue-quotes/internal/solana_balance"
)

func TestXStockBuildRejectsSubstitutedPool(t *testing.T) {
	const mint = "XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp"
	const expectedPool = "ApniVWuZbZoruTAJdyJcLBA4AVw4DKGdV5fHxo6qrAZT"
	upstream := startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/swap/v2/build" ||
			r.URL.Query().Get("outputMint") != mint || r.URL.Query().Get("inputMint") != usdcMint ||
			r.URL.Query().Get("maxAccounts") != "24" {
			t.Errorf("unexpected Jupiter Build request: %s %s", r.Method, r.URL)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"inputMint":%q,"outputMint":%q,"inAmount":"100000000","outAmount":"200000000",
			"otherAmountThreshold":"199800000","swapMode":"ExactIn","slippageBps":10,"transactionVersion":0,
			"routePlan":[{"bps":10000,"swapInfo":{"ammKey":%q,"label":"Raydium CLMM","inputMint":%q,
			"outputMint":%q,"inAmount":"100000000","outAmount":"200000000"}}]}`,
			usdcMint, mint, nvdaPool, usdcMint, mint)
	}))
	rpc := mockRPC(t, func(_ *http.Request, method string, _ []json.RawMessage) string {
		t.Errorf("unapproved Build should fail before querying %s", method)
		return ""
	})
	chain, err := solana_balance.New(rpc.URL, fixtureOwner, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(chain.CloseIdleConnections)
	market, err := jupiter.NewBuildMarketForXStock(newJupiterFixtureClient(t, upstream), chain, mint, expectedPool, 24)
	if err != nil {
		t.Fatal(err)
	}
	_, err = market.PrepareSwap(t.Context(), fixtureOwner, jupiter.SwapRequest{
		Side: "BUY", AssetMint: mint, InAmount: "100000000", MinOutAmount: "199800000", SlippageBPS: 10,
	})
	if !errors.Is(err, quotes.ErrUnavailable) {
		t.Fatalf("substituted pool was not rejected by Build quote validation: %v", err)
	}
}

func TestRaydiumCLMMPoolPinsPair(t *testing.T) {
	const mint = "XsbEhLAtcf6HdfpFZ5xEMdqW8nfAvcsP5bdudRLJzJp"
	program := solana.MustPublicKeyFromBase58("CAMMCzo5YL8w4VFF8KVHrK22GGUsp5VTaW7grrKgrWqK")
	config := solana.MustPublicKeyFromBase58(raydiumConfig)
	mint0, mint1 := solana.MustPublicKeyFromBase58(usdcMint), solana.MustPublicKeyFromBase58(mint)
	decimals0, decimals1 := byte(6), byte(8)
	vault0, vault1 := solana.MustPublicKeyFromBase58(usdcVault), solana.MustPublicKeyFromBase58(usdtVault)
	if bytes.Compare(mint0[:], mint1[:]) > 0 {
		mint0, mint1, decimals0, decimals1, vault0, vault1 = mint1, mint0, decimals1, decimals0, vault1, vault0
	}
	pool, bump, err := solana.FindProgramAddress([][]byte{[]byte("pool"), config[:], mint0[:], mint1[:]}, program)
	if err != nil {
		t.Fatal(err)
	}
	discriminator := sha256.Sum256([]byte("account:PoolState"))
	observation := solana.MustPublicKeyFromBase58(raydiumObs)
	for _, test := range []struct {
		name         string
		programOwner string
		decrement    byte
		disableSwap  byte
		valid        bool
	}{
		{"matching", program.String(), 0, 0, true},
		{"wrong_owner", solana.TokenProgramID.String(), 0, 0, false},
		{"wrong_decimals", program.String(), 1, 0, false},
		{"disabled", program.String(), 0, 16, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			data := make([]byte, 1544)
			copy(data[0:8], discriminator[:8])
			data[8] = bump
			copy(data[9:41], config[:])
			copy(data[73:105], mint0[:])
			copy(data[105:137], mint1[:])
			copy(data[137:169], vault0[:])
			copy(data[169:201], vault1[:])
			copy(data[201:233], observation[:])
			data[233], data[234] = decimals0-test.decrement, decimals1
			data[389] = test.disableSwap

			rpc := mockRPC(t, func(_ *http.Request, method string, params []json.RawMessage) string {
				if method != "getAccountInfo" || len(params) != 2 || string(params[0]) != fmt.Sprintf("%q", pool.String()) {
					t.Errorf("unexpected pool lookup: %s %s", method, params)
					return ""
				}
				return fmt.Sprintf(`{"context":{"slot":12},"value":{"data":[%q,"base64"],"owner":%q,"lamports":1,"executable":false,"space":%d}}`,
					base64.StdEncoding.EncodeToString(data), test.programOwner, len(data))
			})
			client, err := solana_balance.New(rpc.URL, usdcMint, 0)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(client.CloseIdleConnections)

			profile, err := client.RaydiumCLMMPool(t.Context(), pool.String(), mint)
			if !test.valid {
				if err == nil {
					t.Fatal("invalid Raydium state was accepted")
				}
				return
			}
			if err != nil || profile.Pool != pool || profile.Config != config || profile.Observation != observation ||
				profile.USDVault.String() != usdcVault || profile.XStockVault.String() != usdtVault || profile.Bitmap.IsZero() {
				t.Fatalf("unexpected pool profile: %+v, %v", profile, err)
			}
		})
	}
}
