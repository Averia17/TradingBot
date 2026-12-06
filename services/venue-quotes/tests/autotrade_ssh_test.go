package tests

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tradingbot/venue-quotes/internal/jupiter_autotrade"
	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signer_runtime"
	"tradingbot/venue-quotes/internal/jupiter_signing"
	"tradingbot/venue-quotes/internal/solana_balance"
)

const cdpExecutorUser = "cdp-executor"

func TestAutotradeSigner_Readiness(t *testing.T) {
	host := testSSHKey(t)
	executor, identity := testExecutorIdentity(t)
	address := startCDPSignerSSH(t, host, executor, func(ctx context.Context, input io.Reader, output io.Writer) error {
		return jupiter_signer_runtime.RunCDPAutoSign(ctx, input, output, func(string) string { return "" },
			func(string, string) (*solana_balance.Client, error) { return nil, errors.New("RPC unavailable") })
	})
	client, err := jupiter_autotrade.NewCDPSSHSigner(address, cdpExecutorUser, string(ssh.MarshalAuthorizedKey(host.PublicKey())), identity)
	if err != nil {
		t.Fatal(err)
	}
	checks, err := client.Readiness(t.Context())
	if err != nil || checks.CDP || checks.BudgetDB || checks.Solana {
		t.Fatalf("readiness with unavailable dependencies = %+v, %v", checks, err)
	}
}

func TestAutotradeSigner_Success(t *testing.T) {
	host := testSSHKey(t)
	executor, identity := testExecutorIdentity(t)
	request := jupiter_signing.Request{IntentID: buyIntent}
	approval := jupiter_execution.Request{Approval: "test-approval", ApprovalSignature: "test-signature", SignedTransaction: "test-bytes"}
	address := startCDPSignerSSH(t, host, executor, func(_ context.Context, input io.Reader, output io.Writer) error {
		var got jupiter_signing.Request
		if err := json.NewDecoder(input).Decode(&got); err != nil || got.IntentID != request.IntentID {
			return fmt.Errorf("signer got intent %q, want %q", got.IntentID, request.IntentID)
		}
		return json.NewEncoder(output).Encode(approval)
	})
	client, err := jupiter_autotrade.NewCDPSSHSigner(address, cdpExecutorUser, string(ssh.MarshalAuthorizedKey(host.PublicKey())), identity)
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
	address := startCDPSignerSSH(t, host, executor, func(_ context.Context, _ io.Reader, _ io.Writer) error {
		return jupiter_signing.ErrAutomationBudgetExhausted
	})
	client, err := jupiter_autotrade.NewCDPSSHSigner(address, cdpExecutorUser, string(ssh.MarshalAuthorizedKey(host.PublicKey())), identity)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := client.Sign(t.Context(), jupiter_signing.Request{IntentID: buyIntent})
	if signed != (jupiter_execution.Request{}) || !errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted) {
		t.Fatalf("expected a definitive budget refusal, got %v", err)
	}
}

func startCDPSignerSSH(t *testing.T, host, executor ssh.Signer, sign func(context.Context, io.Reader, io.Writer) error) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	config := &ssh.ServerConfig{PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if conn.User() != cdpExecutorUser || !bytes.Equal(key.Marshal(), executor.PublicKey().Marshal()) {
			return nil, errors.New("unexpected signer client")
		}
		return nil, nil
	}}
	config.AddHostKey(host)
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		_, channels, requests, err := ssh.NewServerConn(conn, config)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(requests)
		session, ok := <-channels
		if !ok || session.ChannelType() != "session" {
			return
		}
		channel, commands, err := session.Accept()
		if err != nil {
			return
		}
		defer channel.Close()
		request, ok := <-commands
		var exec struct{ Command string }
		if !ok || request.Type != "exec" || ssh.Unmarshal(request.Payload, &exec) != nil || exec.Command != "jupiter-signer --sign-cdp-auto" {
			return
		}
		_ = request.Reply(true, nil)
		var status uint32
		switch err := sign(t.Context(), channel, channel); {
		case errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted):
			status = 17
		case err != nil:
			status = 1
		}
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
	})
	return listener.Addr().String()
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

func testSSHKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}
