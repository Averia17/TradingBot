package tests

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/ssh"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/local_signer_transport"
)

func TestAutotradeSigner_Success(t *testing.T) {
	host := testSSHKey(t)
	executor, identity := testExecutorIdentity(t)
	request := jupiter_signing.Request{IntentID: buyIntent}
	approval := jupiter_execution.Request{Approval: "test-approval", ApprovalSignature: "test-signature", SignedTransaction: "test-bytes"}
	address := startSignerSSH(t, host, executor, func(_ context.Context, input io.Reader, output io.Writer) error {
		var got jupiter_signing.Request
		if err := json.NewDecoder(input).Decode(&got); err != nil || got.IntentID != request.IntentID {
			return fmt.Errorf("signer got intent %q, want %q", got.IntentID, request.IntentID)
		}
		return json.NewEncoder(output).Encode(approval)
	})
	client, err := jupiter_autotrade.NewLocalSSHSigner(address, local_signer_transport.ExecutorUser, string(ssh.MarshalAuthorizedKey(host.PublicKey())), identity, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := client.Sign(t.Context(), request)
	if err != nil || got != approval {
		t.Fatalf("SSH approval = %+v, error = %v", got, err)
	}
}

func TestAutotradeSigner_BudgetExhausted(t *testing.T) {
	host := testSSHKey(t)
	executor, identity := testExecutorIdentity(t)
	address := startSignerSSH(t, host, executor, func(_ context.Context, _ io.Reader, _ io.Writer) error {
		return jupiter_signing.ErrAutomationBudgetExhausted
	})
	client, err := jupiter_autotrade.NewLocalSSHSigner(address, local_signer_transport.ExecutorUser, string(ssh.MarshalAuthorizedKey(host.PublicKey())), identity, false)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := client.Sign(t.Context(), jupiter_signing.Request{IntentID: buyIntent})
	if signed != (jupiter_execution.Request{}) || !errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted) {
		t.Fatalf("expected a definitive budget refusal, got %v", err)
	}
}

func testExecutorIdentity(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	wire, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		t.Fatal(err)
	}
	raw := pem.EncodeToMemory(wire)
	defer clear(raw)
	executor, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "executor")
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return executor, path
}
