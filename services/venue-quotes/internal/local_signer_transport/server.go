// Package local_signer_transport accepts only the autonomous signing command
// on a loopback SSH listener authenticated by a pinned executor key.
package local_signer_transport

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tradingbot/venue-quotes/internal/jupiter_signing"
)

const (
	Command                   = "jupiter-signer --sign-local-auto"
	ExecutorUser              = "tradingbot-signer"
	BudgetExhaustedExitStatus = 17
	maxWireBytes              = 16 << 10
	maxConnections            = 4
	handshakeTimeout          = 5 * time.Second
	sessionTimeout            = 24 * time.Second
)

// Serve lets a separately launched signer expose one fixed request over SSH.
// The caller owns the signing policy and key vault. No shell is started.
func Serve(ctx context.Context, address string, host ssh.Signer, executor ssh.PublicKey,
	sign func(context.Context, io.Reader, io.Writer) error) error {
	hostname, port, err := net.SplitHostPort(address)
	portNumber, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || portNumber == 0 || !net.ParseIP(hostname).IsLoopback() || sign == nil {
		return errors.New("local signer requires a numeric loopback address, port and signing handler")
	}
	config, err := serverConfig(host, executor)
	if err != nil {
		return err
	}
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return errors.New("local signer loopback listener unavailable")
	}
	return serveListener(ctx, listener, config, sign)
}

func serverConfig(host ssh.Signer, executor ssh.PublicKey) (*ssh.ServerConfig, error) {
	if host == nil || host.PublicKey() == nil || executor == nil || host.PublicKey().Type() != ssh.KeyAlgoED25519 ||
		executor.Type() != ssh.KeyAlgoED25519 || bytes.Equal(host.PublicKey().Marshal(), executor.Marshal()) {
		return nil, errors.New("local signer requires distinct Ed25519 host and executor keys")
	}
	pin := bytes.Clone(executor.Marshal())
	config := &ssh.ServerConfig{
		PublicKeyAuthAlgorithms: []string{ssh.KeyAlgoED25519},
		MaxAuthTries:            2,
		PublicKeyCallback: func(conn ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if conn.User() != ExecutorUser || !bytes.Equal(pin, key.Marshal()) {
				return nil, errors.New("local signer executor identity rejected")
			}
			return &ssh.Permissions{}, nil
		},
	}
	config.AddHostKey(host)
	return config, nil
}

func serveListener(ctx context.Context, listener net.Listener, config *ssh.ServerConfig,
	sign func(context.Context, io.Reader, io.Writer) error) error {
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer func() {
		stop()
		cancel()
		listener.Close()
		workers.Wait()
	}()
	active := make(chan struct{}, maxConnections)
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return errors.New("local signer listener closed unexpectedly")
		}
		select {
		case active <- struct{}{}:
			workers.Go(func() {
				defer func() { <-active }()
				serveConnection(ctx, conn, config, sign)
			})
		default:
			conn.Close()
		}
	}
}

func serveConnection(ctx context.Context, conn net.Conn, config *ssh.ServerConfig,
	sign func(context.Context, io.Reader, io.Writer) error) {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	if conn.SetDeadline(time.Now().Add(handshakeTimeout)) != nil {
		return
	}
	sshConn, channels, requests, err := ssh.NewServerConn(conn, config)
	if err != nil {
		return
	}
	defer sshConn.Close()
	ctx, cancel := context.WithTimeout(ctx, sessionTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	if conn.SetDeadline(deadline) != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	var sessionDone chan struct{}
	defer func() {
		if sessionDone != nil {
			cancel()
			conn.Close()
			<-sessionDone
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sessionDone:
			return
		case pending, ok := <-channels:
			if !ok {
				return
			}
			if sessionDone != nil || pending.ChannelType() != "session" || len(pending.ExtraData()) != 0 {
				_ = pending.Reject(ssh.Prohibited, "only one signing session is available")
				continue
			}
			channel, requests, err := pending.Accept()
			if err != nil {
				return
			}
			sessionDone = make(chan struct{})
			go func(done chan struct{}) {
				defer close(done)
				serveSession(ctx, channel, requests, sign)
			}(sessionDone)
		}
	}
}

func serveSession(ctx context.Context, channel ssh.Channel, requests <-chan *ssh.Request,
	sign func(context.Context, io.Reader, io.Writer) error) {
	defer channel.Close()
	for {
		select {
		case <-ctx.Done():
			return
		case request, ok := <-requests:
			if !ok {
				return
			}
			var command struct{ Command string }
			if request.Type != "exec" || !request.WantReply || ssh.Unmarshal(request.Payload, &command) != nil || command.Command != Command {
				_ = request.Reply(false, nil)
				continue
			}
			if request.Reply(true, nil) != nil {
				return
			}
			go ssh.DiscardRequests(requests)
			status := uint32(1)
			err := signRequest(ctx, channel, sign)
			switch {
			case err == nil:
				status = 0
			case errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted):
				status = BudgetExhaustedExitStatus
			}
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			return
		}
	}
}

func signRequest(ctx context.Context, channel ssh.Channel, sign func(context.Context, io.Reader, io.Writer) error) error {
	input, err := io.ReadAll(io.LimitReader(channel, maxWireBytes+1))
	defer clear(input)
	if err != nil || len(input) == 0 || len(input) > maxWireBytes || ctx.Err() != nil {
		return errors.New("local signer request rejected")
	}
	var output boundedOutput
	defer func() { clear(output.buffer.Bytes()) }()
	err = sign(ctx, bytes.NewReader(input), &output)
	if errors.Is(err, jupiter_signing.ErrAutomationBudgetExhausted) && !output.rejected && output.buffer.Len() == 0 && ctx.Err() == nil {
		return err
	}
	if err != nil || output.rejected || output.buffer.Len() == 0 || ctx.Err() != nil {
		return errors.New("local signer approval unavailable")
	}
	wrote, err := channel.Write(output.buffer.Bytes())
	if err == nil && wrote != output.buffer.Len() {
		return io.ErrShortWrite
	}
	return err
}

type boundedOutput struct {
	buffer   bytes.Buffer
	rejected bool
}

func (output *boundedOutput) Write(p []byte) (int, error) {
	if output.rejected || len(p) > maxWireBytes-output.buffer.Len() {
		output.rejected = true
		return 0, errors.New("local signer approval exceeds response limit")
	}
	return output.buffer.Write(p)
}
