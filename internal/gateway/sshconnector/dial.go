package sshconnector

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/encoding/protojson"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/gateway"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// dialTimeout bounds Dial: the dial and the SSH handshake together.
const dialTimeout = 10 * time.Second

// Dial signs in to the ssh resource r with s (password or private_key) as
// s.Username, else the resource login, through dial; hostKey checks the
// host key (the resource's host key algorithms as for a session). ctx and
// 10 s bound the dial and the handshake only; the caller closes the
// client. A refused login wraps gateway.ErrTargetAuth. Errors never carry
// the secret.
func Dial(ctx context.Context, r sdkgw.Resource, s sdkgw.Secret, hostKey gossh.HostKeyCallback,
	dial func(ctx context.Context, network, addr string) (net.Conn, error)) (*gossh.Client, error) {
	var cfg sshv1.Config
	if err := protojson.Unmarshal(r.Config, &cfg); err != nil {
		return nil, fmt.Errorf("ssh: resource config: %w", err)
	}
	login := cmp.Or(s.Username, cfg.GetLogin())
	auth, err := authMethod(ctx, &gateway.Session{Secret: gateway.Secret{Kind: s.Kind, Value: s.Value}}, login)
	if err != nil {
		return nil, err
	}
	ccfg := &gossh.ClientConfig{User: login, Auth: []gossh.AuthMethod{auth}, HostKeyCallback: hostKey, Timeout: dialTimeout}
	if !cfg.GetHostCertRequired() {
		ccfg.HostKeyAlgorithms = tofuHostKeyAlgos
	}
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	return connect(ctx, dial, targetAddr(&cfg), ccfg, dialTimeout)
}

// targetAddr is the host:port of cfg, port 22 by default.
func targetAddr(cfg *sshv1.Config) string {
	port := cfg.GetPort()
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(cfg.GetHost(), strconv.FormatUint(uint64(port), 10))
}

// connect dials addr through dial and runs the SSH handshake with cfg
// within timeout; a cancel of ctx before the handshake is over closes the
// connection and fails it.
func connect(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), addr string,
	cfg *gossh.ClientConfig, timeout time.Duration) (*gossh.Client, error) {
	conn, err := dial(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("ssh: dial target: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	client, err := handshake(conn, addr, cfg, timeout)
	if stop() && err == nil {
		return client, nil
	}
	_ = conn.Close()
	return nil, cmp.Or(err, ctx.Err())
}

// handshake runs the SSH handshake on conn within timeout. A host key the
// server refuses fails it with an error wrapping gateway.ErrHostKeyMismatch,
// a refused login with one wrapping gateway.ErrTargetAuth.
func handshake(conn net.Conn, addr string, cfg *gossh.ClientConfig, timeout time.Duration) (*gossh.Client, error) {
	if timeout > 0 {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}
	cc, chans, reqs, err := gossh.NewClientConn(conn, addr, cfg)
	if err != nil && strings.Contains(err.Error(), "ssh: unable to authenticate") { // x/crypto/ssh has no error type for it
		return nil, fmt.Errorf("%w: %v", gateway.ErrTargetAuth, err) //nolint:errorlint // one cause: the refusal, its text kept
	}
	if err != nil {
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return gossh.NewClient(cc, chans, reqs), nil
}
