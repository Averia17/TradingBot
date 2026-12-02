package tests

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tradingbot/venue-quotes/internal/local_signer_transport"
)

func TestLocalSSH_Success(t *testing.T) {
	var calls atomic.Int32
	address, host, executor := testServer(t, func(_ context.Context, input io.Reader, output io.Writer) error {
		calls.Add(1)
		_, err := io.Copy(output, input)
		return err
	})
	for _, wrong := range []struct {
		user string
		key  ssh.Signer
	}{{local_signer_transport.ExecutorUser, testSSHKey(t)}, {"other", executor}} {
		client, err := dialTestSigner(address, wrong.user, host.PublicKey(), wrong.key)
		if err == nil {
			client.Close()
			t.Fatal("an unpinned executor identity connected")
		}
	}
	client, err := dialTestSigner(address, local_signer_transport.ExecutorUser, host.PublicKey(), executor)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if ok, _, err := client.SendRequest("tcpip-forward", true, nil); err != nil || ok {
		t.Fatalf("global forwarding was not denied: %v, %v", ok, err)
	}
	if ch, _, err := client.OpenChannel("direct-tcpip", nil); err == nil {
		ch.Close()
		t.Fatal("forwarding channel was accepted")
	}
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if second, err := client.NewSession(); err == nil {
		second.Close()
		t.Fatal("another session was accepted")
	}
	if err := session.RequestPty("xterm", 20, 20, nil); err == nil {
		t.Fatal("PTY was accepted")
	}
	if err := session.Setenv("PATH", "/tmp"); err == nil {
		t.Fatal("environment modification was accepted")
	}
	if err := session.Shell(); err == nil {
		t.Fatal("shell was accepted")
	}
	if err := session.Start("jupiter-signer --sign-kms-auto"); err == nil {
		t.Fatal("an unrelated command was executed")
	}
	session.Stdin = strings.NewReader("fixture")
	got, err := session.Output(local_signer_transport.Command)
	if err != nil || string(got) != "fixture" || calls.Load() != 1 {
		t.Fatalf("fixed command returned %q after %d calls: %v", got, calls.Load(), err)
	}
}

func TestLocalSSH_OversizedPayload(t *testing.T) {
	var calls atomic.Int32
	address, host, executor := testServer(t, func(_ context.Context, _ io.Reader, output io.Writer) error {
		calls.Add(1)
		_, _ = io.WriteString(output, strings.Repeat("a", (16<<10)+1))
		return nil
	})
	for _, input := range []string{strings.Repeat("a", (16<<10)+1), "bounded"} {
		client, err := dialTestSigner(address, local_signer_transport.ExecutorUser, host.PublicKey(), executor)
		if err != nil {
			t.Fatal(err)
		}
		session, err := client.NewSession()
		if err != nil {
			client.Close()
			t.Fatal(err)
		}
		session.Stdin = strings.NewReader(input)
		output, err := session.Output(local_signer_transport.Command)
		client.Close()
		if err == nil || len(output) != 0 {
			t.Fatalf("oversized message was accepted: %d bytes, %v", len(output), err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("oversized input reached signing: %d callbacks", calls.Load())
	}
}

func TestLocalSSH_InvalidConfiguration(t *testing.T) {
	host, executor := testSSHKey(t), testSSHKey(t)
	sign := func(context.Context, io.Reader, io.Writer) error { return nil }
	for _, address := range []string{"localhost:1234", ":1234", "0.0.0.0:1234", "[::]:1234", "127.0.0.1:0", "127.0.0.1:65536"} {
		if err := local_signer_transport.Serve(t.Context(), address, host, executor.PublicKey(), sign); err == nil {
			t.Fatalf("accepted non-pinned address %q", address)
		}
	}
	if err := local_signer_transport.Serve(t.Context(), "127.0.0.1:1234", host, host.PublicKey(), sign); err == nil {
		t.Fatal("the same key was accepted for both SSH identities")
	}
}

func testServer(t *testing.T, sign func(context.Context, io.Reader, io.Writer) error) (string, ssh.Signer, ssh.Signer) {
	t.Helper()
	host, executor := testSSHKey(t), testSSHKey(t)
	return startSignerSSH(t, host, executor, sign), host, executor
}

func startSignerSSH(t *testing.T, host, executor ssh.Signer, sign func(context.Context, io.Reader, io.Writer) error) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- local_signer_transport.Serve(ctx, address, host, executor.PublicKey(), sign) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(time.Second):
			t.Error("listener did not release its connections on cancellation")
		}
	})
	probeDeadline := time.Now().Add(time.Second)
	for {
		probe, err := net.DialTimeout("tcp", address, 50*time.Millisecond)
		if err == nil {
			probe.Close()
			return address
		}
		if time.Now().After(probeDeadline) {
			t.Fatalf("local signer listener did not start: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func testSSHKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func dialTestSigner(address, user string, host ssh.PublicKey, key ssh.Signer) (*ssh.Client, error) {
	return ssh.Dial("tcp", address, &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(key)}, HostKeyCallback: ssh.FixedHostKey(host), Timeout: time.Second,
	})
}
