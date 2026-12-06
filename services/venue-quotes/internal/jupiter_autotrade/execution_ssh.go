package jupiter_autotrade

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"tradingbot/venue-quotes/internal/jupiter_execution"
	"tradingbot/venue-quotes/internal/jupiter_signing"
)

const (
	cdpSignSSHCommand = "jupiter-signer --sign-cdp-auto"
	autoSignWireLimit = 16 << 10
	autoSignTimeout   = 30 * time.Second
)

var sshUser = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,31}$`)
var ErrSignerSSHAuthentication = errors.New("autonomous signer SSH authentication failed")
var ErrSignerSSHConnection = errors.New("autonomous signer SSH connection unavailable")

// SSHSigner can request one verified signature using a dedicated SSH identity.
// The pinned host must force the signer command for this identity and disable
// forwarding and interactive sessions.
type SSHSigner struct {
	address string
	config  ssh.ClientConfig
}

func NewCDPSSHSigner(address, username, hostKey, identityPath string) (*SSHSigner, error) {
	host, port, addressErr := net.SplitHostPort(address)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if addressErr != nil || portErr != nil || portNumber == 0 || host == "" || !sshUser.MatchString(username) || !filepath.IsAbs(identityPath) {
		return nil, errors.New("invalid autonomous signer SSH address, user or identity path")
	}
	if len(hostKey) > autoSignWireLimit || strings.ContainsAny(strings.TrimSpace(hostKey), "\r\n") {
		return nil, errors.New("invalid autonomous signer SSH host key")
	}
	pinnedHost, _, options, rest, err := ssh.ParseAuthorizedKey([]byte(hostKey))
	if err != nil || pinnedHost.Type() != ssh.KeyAlgoED25519 || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("autonomous signer SSH requires one pinned Ed25519 host key")
	}
	key, err := readSSHIdentity(identityPath)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(pinnedHost.Marshal(), key.PublicKey().Marshal()) {
		return nil, errors.New("autonomous signer host and client require distinct SSH keys")
	}
	return &SSHSigner{address: address, config: ssh.ClientConfig{
		User: username, Auth: []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(pinnedHost), HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
	}}, nil
}

func readSSHIdentity(path string) (ssh.Signer, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("autonomous signer SSH identity is unavailable")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > autoSignWireLimit {
		return nil, errors.New("invalid autonomous signer SSH identity file")
	}
	raw, err := io.ReadAll(io.LimitReader(file, autoSignWireLimit+1))
	defer clear(raw)
	if err != nil || len(raw) > autoSignWireLimit {
		return nil, errors.New("could not read autonomous signer SSH identity")
	}
	key, err := ssh.ParsePrivateKey(raw)
	if err != nil || key.PublicKey().Type() != ssh.KeyAlgoED25519 {
		return nil, errors.New("autonomous signer SSH requires a dedicated Ed25519 client key")
	}
	return key, nil
}

// Check verifies the host key and client authentication without opening a session.
func (signer *SSHSigner) Check(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, autoSignTimeout)
	defer cancel()
	_, closeClient, err := signer.connect(ctx)
	if err != nil {
		return err
	}
	closeClient()
	return nil
}

func (signer *SSHSigner) connect(ctx context.Context) (*ssh.Client, func(), error) {
	conn, err := (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", signer.address)
	if err != nil {
		return nil, nil, ErrSignerSSHConnection
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	closeConn := func() {
		stop()
		_ = conn.Close()
	}
	deadline, _ := ctx.Deadline()
	if err := conn.SetDeadline(deadline); err != nil {
		closeConn()
		return nil, nil, errors.New("could not apply autonomous signer SSH deadline")
	}
	sshConn, channels, messages, err := ssh.NewClientConn(conn, signer.address, &signer.config)
	if err != nil {
		closeConn()
		return nil, nil, ErrSignerSSHAuthentication
	}
	client := ssh.NewClient(sshConn, channels, messages)
	return client, func() {
		stop()
		_ = client.Close()
	}, nil
}

func (signer *SSHSigner) Sign(ctx context.Context, request jupiter_signing.Request) (jupiter_execution.Request, error) {
	var signed jupiter_execution.Request
	input, err := json.Marshal(request)
	if err != nil || len(input) > autoSignWireLimit {
		return signed, errors.New("invalid automatic signer request")
	}
	ctx, cancel := context.WithTimeout(ctx, autoSignTimeout)
	defer cancel()
	client, closeClient, err := signer.connect(ctx)
	if err != nil {
		return signed, err
	}
	defer closeClient()
	session, err := client.NewSession()
	if err != nil {
		return signed, errors.New("autonomous signer SSH session unavailable")
	}
	defer session.Close()
	session.Stdin = bytes.NewReader(input)
	session.Stderr = io.Discard
	stdout, err := session.StdoutPipe()
	if err != nil || session.Start(cdpSignSSHCommand) != nil {
		return signed, errors.New("autonomous signer SSH command could not start")
	}
	response, err := io.ReadAll(io.LimitReader(stdout, autoSignWireLimit+1))
	if err != nil || len(response) > autoSignWireLimit {
		return signed, errors.New("autonomous signer SSH command did not return an approval")
	}
	if err := session.Wait(); err != nil {
		var exit *ssh.ExitError
		if len(response) == 0 && errors.As(err, &exit) && exit.ExitStatus() == jupiter_signing.AutomationBudgetExhaustedExitCode {
			return signed, jupiter_signing.ErrAutomationBudgetExhausted
		}
		return signed, errors.New("autonomous signer SSH command did not return an approval")
	}
	decoder := json.NewDecoder(bytes.NewReader(response))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&signed) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		signed.Approval == "" || signed.ApprovalSignature == "" || signed.SignedTransaction == "" {
		return jupiter_execution.Request{}, errors.New("autonomous signer SSH returned an invalid approval response")
	}
	return signed, nil
}

func (signer *SSHSigner) Readiness(ctx context.Context) (jupiter_signing.Readiness, error) {
	var report jupiter_signing.Readiness
	ctx, cancel := context.WithTimeout(ctx, autoSignTimeout)
	defer cancel()
	client, closeClient, err := signer.connect(ctx)
	if err != nil {
		return report, err
	}
	defer closeClient()
	session, err := client.NewSession()
	if err != nil {
		return report, errors.New("autonomous signer readiness session unavailable")
	}
	defer session.Close()
	session.Stdin = strings.NewReader(jupiter_signing.ReadinessRequest)
	session.Stderr = io.Discard
	stdout, err := session.StdoutPipe()
	if err != nil || session.Start(cdpSignSSHCommand) != nil {
		return report, errors.New("autonomous signer readiness command unavailable")
	}
	data, err := io.ReadAll(io.LimitReader(stdout, 1025))
	if err != nil || len(data) > 1024 || session.Wait() != nil {
		return report, errors.New("autonomous signer readiness unavailable")
	}
	var fields map[string]*bool
	if json.Unmarshal(data, &fields) != nil || len(fields) != 3 ||
		fields["signer_budget_db"] == nil || fields["coinbase_cdp"] == nil || fields["signer_solana_rpc"] == nil {
		return report, errors.New("autonomous signer returned an invalid readiness response")
	}
	return jupiter_signing.Readiness{BudgetDB: *fields["signer_budget_db"], CDP: *fields["coinbase_cdp"],
		Solana: *fields["signer_solana_rpc"]}, nil
}
