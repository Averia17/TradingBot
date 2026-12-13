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
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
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

func TestSignerHealthCommand_ReusesReadiness(t *testing.T) {
	binary := buildCommand(t, "jupiter-autotrade")
	for _, cdpReady := range []bool{true, false} {
		name := "success"
		wantStatus, wantCDP := http.StatusOK, "ok"
		if !cdpReady {
			name = "upstream_error"
			wantStatus, wantCDP = http.StatusServiceUnavailable, "authenticated_read_failed"
		}
		t.Run(name, func(t *testing.T) {
			host := testSSHKey(t)
			executor, identity := testExecutorIdentity(t)
			var probes atomic.Int32
			address := startCDPSignerSSH(t, host, executor, func(_ context.Context, input io.Reader, output io.Writer) error {
				probes.Add(1)
				if data, err := io.ReadAll(io.LimitReader(input, 128)); err != nil || string(data) != jupiter_signing.ReadinessRequest {
					return errors.New("expected a readiness request")
				}
				return json.NewEncoder(output).Encode(jupiter_signing.Readiness{BudgetDB: true, CDP: cdpReady, Solana: true})
			})
			root := t.TempDir()
			config, err := json.Marshal(map[string]any{
				"schema_version": "1", "owner": usdcMint, "archive_root": root,
				"market_input_ref": "market.json", "max_archive_age": "1h",
				"identity": map[string]string{"instrument_id": jupiter_autotrade.ResearchInstrumentID},
				"buy":      map[string]string{"owner": usdcMint, "output_mint": jupiter_autotrade.NVDAxMint},
				"sell":     map[string]string{"owner": usdcMint, "input_mint": jupiter_autotrade.NVDAxMint},
				"signer": map[string]string{"backend": "coinbase_cdp", "address": address, "user": cdpExecutorUser,
					"identity_file": identity, "host_key": string(ssh.MarshalAuthorizedKey(host.PublicKey()))},
			})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(root, "settings.json")
			if err := os.WriteFile(path, config, 0600); err != nil {
				t.Fatal(err)
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			listen := listener.Addr().String()
			if err := listener.Close(); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			cmd := command(t, ctx, binary, []string{"TRADINGBOT_ENV=prod",
				"TRADINGBOT_JUPITER_HEALTH_LISTEN=" + listen, "TRADINGBOT_JUPITER_AUTOTRADE_CONFIG=" + path}, "--serve-signer-health")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			var exitErr error
			go func() {
				exitErr = cmd.Wait()
				close(exited)
			}()
			t.Cleanup(func() {
				cancel()
				<-exited
			})
			client := &http.Client{Timeout: 5 * time.Second}
			url := "http://" + listen + "/readyz"
			var first *http.Response
			deadline := time.Now().Add(5 * time.Second)
			for first == nil {
				first, err = client.Get(url)
				if err != nil {
					select {
					case <-exited:
						t.Fatalf("signer health exited: %v\n%s", exitErr, stderr.String())
					default:
					}
					if time.Now().After(deadline) {
						t.Fatal(err)
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			check := func(response *http.Response) {
				t.Helper()
				defer response.Body.Close()
				var report struct{ Checks map[string]string }
				if err := json.NewDecoder(response.Body).Decode(&report); err != nil {
					t.Fatal(err)
				}
				if response.StatusCode != wantStatus || report.Checks["signer_ssh"] != "ok" || report.Checks["coinbase_cdp"] != wantCDP {
					t.Fatalf("readiness = HTTP %d, %v, want HTTP %d and Coinbase %s", response.StatusCode, report.Checks, wantStatus, wantCDP)
				}
			}
			check(first)
			for range 3 {
				response, err := client.Get(url)
				if err != nil {
					t.Fatal(err)
				}
				check(response)
			}
			if got := probes.Load(); got != 1 {
				t.Fatalf("readiness probes = %d, want 1", got)
			}
		})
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
		defer listener.Close()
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
