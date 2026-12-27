package sshconnector

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/encoding/protojson"

	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/platform/sshca"
)

// caStand is a CA target: hostCA signs its host certificate for 127.0.0.1,
// targetCA the session certificates it accepts. It records SignCert and
// CheckHostCert calls.
type caStand struct {
	tg                        *sshtest.Target
	hostCA, targetCA, hostKey gossh.Signer
	mu                        sync.Mutex
	calls                     []signCall
	addrs                     []string
}

type signCall struct {
	login string
	key   []byte
}

func newCAStand(t testing.TB) *caStand {
	t.Helper()
	st := &caStand{hostCA: newSigner(t), targetCA: newSigner(t), hostKey: newSigner(t)}
	st.tg = sshtest.StartCATarget(t, st.hostKey, st.hostCert(t), []gossh.PublicKey{st.targetCA.PublicKey()})
	return st
}

func newSigner(t testing.TB) gossh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	s, err := gossh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return s
}

func (st *caStand) hostCert(t testing.TB) *gossh.Certificate {
	t.Helper()
	c, err := sshca.SignHost(st.hostCA, st.hostKey.PublicKey(), []string{"127.0.0.1"}, 1, time.Now())
	require.NoError(t, err)
	return c
}

// sign is the server's SignTargetCert: a session certificate of pub (wire
// form) for login. It runs on the Serve goroutine: no require.
func (st *caStand) sign(login string, pub []byte) ([]byte, error) {
	k, err := gossh.ParsePublicKey(pub)
	if err != nil {
		return nil, err
	}
	c, err := sshca.SignTarget(st.targetCA, k, login, "werbot:test", 1, sshca.TargetOptions{}, time.Now())
	if err != nil {
		return nil, err
	}
	return c.Marshal(), nil
}

// session is an exec session of the resource cfg at addr with the ssh_ca
// credential; PinKey fails the test.
func (st *caStand) session(t testing.TB, addr string, cfg *sshv1.Config) *gateway.Session {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	p, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	cfg.Host, cfg.Port = host, uint32(p)
	raw, err := protojson.Marshal(cfg)
	require.NoError(t, err)
	return &gateway.Session{
		ID: uuid.New(), Kind: gateway.KindExec, Front: "test", User: gateway.User{ID: uuid.New(), Login: "alice"},
		Resource: gateway.Resource{ID: uuid.New(), Name: "target", Type: "ssh", Config: raw},
		Secret:   gateway.Secret{Kind: "ssh_ca"},
		PinKey:   func(string, []byte) error { t.Error("PinKey called for a host_cert_required resource"); return nil },
		SignCert: func(_ context.Context, login string, pub []byte) ([]byte, error) {
			st.mu.Lock()
			st.calls = append(st.calls, signCall{login, pub})
			st.mu.Unlock()
			return st.sign(login, pub)
		},
		CheckHostCert: st.checkHostCert,
		Recording:     &recSink{},
		Dial:          (&net.Dialer{}).DialContext,
	}
}

// checkHostCert mirrors gateway.checkHostCert (hostcert.go) against hostCA:
// a refusal wraps ErrHostKeyMismatch, a bare key also ErrHostCertRequired.
func (st *caStand) checkHostCert(addr string, key []byte) error {
	st.mu.Lock()
	st.addrs = append(st.addrs, addr)
	st.mu.Unlock()
	k, err := gossh.ParsePublicKey(key)
	if err != nil {
		return fmt.Errorf("%w: %w", gateway.ErrHostKeyMismatch, err)
	}
	c := &gossh.CertChecker{
		IsHostAuthority: func(a gossh.PublicKey, _ string) bool {
			return bytes.Equal(a.Marshal(), st.hostCA.PublicKey().Marshal())
		},
		HostKeyFallback: func(string, net.Addr, gossh.PublicKey) error { return gateway.ErrHostCertRequired },
	}
	if err := c.CheckHostKey(addr, nil, k); err != nil {
		return fmt.Errorf("%w: %w", gateway.ErrHostKeyMismatch, err)
	}
	return nil
}

func (st *caStand) signCalls() []signCall {
	st.mu.Lock()
	defer st.mu.Unlock()
	return slices.Clone(st.calls)
}

func (st *caStand) checkedAddrs() []string {
	st.mu.Lock()
	defer st.mu.Unlock()
	return slices.Clone(st.addrs)
}

// recvCert is the next user certificate the target accepted.
func recvCert(t *testing.T, tg *sshtest.Target) *gossh.Certificate {
	t.Helper()
	select {
	case c := <-tg.Certs:
		return c
	case <-time.After(waitFor):
		t.Fatal("the target accepted no certificate")
		return nil
	}
}

// unreachedTarget is an address and a channel that receives on every
// connection to it: a test that must not reach a target checks it is empty.
func unreachedTarget(t *testing.T) (string, chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan struct{}, 16)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
			accepted <- struct{}{}
		}
	}()
	return ln.Addr().String(), accepted
}
