package tests

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/coinbase/cdp-sdk/go/openapi"
	solana "github.com/solana-foundation/solana-go/v2"

	"tradingbot/venue-quotes/internal/solana_cdp"
)

func TestSolanaCDP_ExactWalletAndApprovalSignatures(t *testing.T) {
	walletPublic, walletPrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	approvalPublic, approvalPrivate, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	wallet, approval := solana.PublicKeyFromBytes(walletPublic), solana.PublicKeyFromBytes(approvalPublic)
	message := solana.Message{
		AccountKeys:     []solana.PublicKey{wallet, solana.SystemProgramID},
		Header:          solana.MessageHeader{NumRequiredSignatures: 1, NumReadonlyUnsignedAccounts: 1},
		RecentBlockhash: solana.Hash{7},
		Instructions:    []solana.CompiledInstruction{{ProgramIDIndex: 1, Accounts: []uint16{0}, Data: []byte{7}}},
	}
	message.SetVersion(solana.MessageVersionV0)
	walletWire, err := message.MarshalBinary()
	if err != nil {
		t.Fatal(err)
	}
	approvalWire := []byte("TradingBot Solana RPC Swap Approval v3\n{}")
	for _, scenario := range []struct {
		name                               string
		readiness, alterAccount            bool
		diagnostic, alterTransaction       bool
		alterApproval, rateLimitWallet     bool
		wantAccountReads, wantSigningCalls int32
	}{
		{name: "success", wantSigningCalls: 2},
		{name: "changed_message_with_valid_signature", alterTransaction: true, wantSigningCalls: 2},
		{name: "wrong_approval_signature", alterApproval: true, wantSigningCalls: 2},
		{name: "readiness_only_reads_accounts", readiness: true, wantAccountReads: 2},
		{name: "readiness_rejects_wrong_account", readiness: true, alterAccount: true, wantAccountReads: 1},
		{name: "diagnostic_signs_both_keys", diagnostic: true, wantSigningCalls: 2},
		{name: "diagnostic_rejects_bad_wallet_signature", diagnostic: true, alterTransaction: true, wantSigningCalls: 1},
		{name: "diagnostic_rejects_bad_approval_signature", diagnostic: true, alterApproval: true, wantSigningCalls: 2},
		{name: "diagnostic_does_not_retry_rate_limit", diagnostic: true, rateLimitWallet: true, wantSigningCalls: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			var accountReads, signatureRequests atomic.Int32
			stub := startHTTP(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					accountReads.Add(1)
				case http.MethodPost:
					signatureRequests.Add(1)
				}
				w.Header().Set("Content-Type", "application/json")
				path := "/v2/solana/accounts/"
				switch {
				case r.Method == http.MethodGet && r.URL.Path == path+wallet.String():
					address := wallet
					if scenario.alterAccount {
						address = approval
					}
					_ = json.NewEncoder(w).Encode(openapi.SolanaAccount{Address: address.String()})
				case r.Method == http.MethodGet && r.URL.Path == path+approval.String():
					_ = json.NewEncoder(w).Encode(openapi.SolanaAccount{Address: approval.String()})
				case r.Method == http.MethodPost && r.URL.Path == path+wallet.String()+"/sign/transaction":
					if scenario.rateLimitWallet {
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = w.Write([]byte("{}"))
						return
					}
					var input openapi.SignSolanaTransactionJSONRequestBody
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Network == nil || *input.Network != "solana" {
						t.Error("invalid CDP signing request")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					tx, err := solana.TransactionFromBase64(input.Transaction)
					if err != nil || len(tx.Signatures) != 1 || tx.Signatures[0] != (solana.Signature{}) {
						t.Error("expected an unsigned transaction from the CDP adapter")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if scenario.diagnostic && (len(tx.Message.Instructions) != 0 || tx.Message.RecentBlockhash == (solana.Hash{})) {
						t.Error("the diagnostic must have no instructions and use a locally generated blockhash")
					}
					if scenario.alterTransaction {
						tx.Message.RecentBlockhash = solana.Hash{9}
					}
					wire, _ := tx.Message.MarshalBinary()
					copy(tx.Signatures[0][:], ed25519.Sign(walletPrivate, wire))
					encoded, _ := tx.ToBase64()
					_ = json.NewEncoder(w).Encode(map[string]string{"signedTransaction": encoded})
				case r.Method == http.MethodPost && r.URL.Path == path+approval.String()+"/sign/message":
					var input openapi.SignSolanaMessageJSONRequestBody
					if err := json.NewDecoder(r.Body).Decode(&input); err != nil ||
						(!scenario.diagnostic && !bytes.Equal([]byte(input.Message), approvalWire)) ||
						(scenario.diagnostic && !bytes.HasPrefix([]byte(input.Message), []byte("TradingBot CDP signer diagnostic v1\n"))) {
						t.Error("CDP received a different approval message")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					private := approvalPrivate
					if scenario.alterApproval {
						private = walletPrivate
					}
					var signature solana.Signature
					copy(signature[:], ed25519.Sign(private, []byte(input.Message)))
					_ = json.NewEncoder(w).Encode(map[string]string{"signature": signature.String()})
				default:
					t.Errorf("unexpected CDP request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			client, err := openapi.NewClientWithResponses(stub.URL, openapi.WithHTTPClient(stub.Client()))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if reads, signs := accountReads.Load(), signatureRequests.Load(); reads != scenario.wantAccountReads || signs != scenario.wantSigningCalls {
					t.Errorf("CDP requests: %d reads and %d signing calls, want %d reads and %d signing calls",
						reads, signs, scenario.wantAccountReads, scenario.wantSigningCalls)
				}
			})
			walletKey, approvalKey, err := solana_cdp.NewKeys(client, wallet, approval)
			if err != nil {
				t.Fatal(err)
			}
			if scenario.readiness {
				err := solana_cdp.CheckAccounts(t.Context(), walletKey, approvalKey)
				if (err != nil) != scenario.alterAccount {
					t.Fatalf("unexpected account readiness result: %v", err)
				}
				return
			}
			if scenario.diagnostic {
				err := solana_cdp.CheckSignatures(t.Context(), walletKey, approvalKey)
				if (err != nil) != (scenario.alterTransaction || scenario.alterApproval || scenario.rateLimitWallet) {
					t.Fatalf("unexpected signing diagnostic result: %v", err)
				}
				return
			}
			walletSignature, err := walletKey.Sign(t.Context(), walletWire)
			if (err != nil) != scenario.alterTransaction || (err == nil && !ed25519.Verify(walletPublic, walletWire, walletSignature)) {
				t.Fatalf("unexpected wallet signature outcome: %v", err)
			}
			approvalSignature, err := approvalKey.Sign(t.Context(), approvalWire)
			if (err != nil) != scenario.alterApproval || (err == nil && !ed25519.Verify(approvalPublic, approvalWire, approvalSignature)) {
				t.Fatalf("unexpected approval signature outcome: %v", err)
			}
		})
	}
}
