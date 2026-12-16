package sshconnector

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// countingProxy forwards TCP connections to target and counts them: one
// connection is one login attempt of the connector.
func countingProxy(t *testing.T, target string) (string, *atomic.Int64) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	var n atomic.Int64
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			go func() {
				defer c.Close()
				up, err := net.Dial("tcp", target)
				if err != nil {
					return
				}
				defer up.Close()
				go func() { _, _ = io.Copy(up, c); _ = up.Close() }()
				_, _ = io.Copy(c, up)
			}()
		}
	}()
	return ln.Addr().String(), &n
}

// refetchSession is an exec of "echo ok" with credential kind/old through
// a counting proxy to tg; RefreshCredential answers fresh.
func refetchSession(t *testing.T, tg *sshtest.Target, kind string, old, fresh []byte) (*gateway.Session, context.Context, *atomic.Int64, *lockedBuffer) {
	t.Helper()
	addr, conns := countingProxy(t, tg.Addr)
	s := newSession(t, &sshtest.Target{Addr: addr}, gateway.KindExec)
	s.Secret = gateway.Secret{Kind: kind, Value: old}
	stdout, _ := attachExec(s, "echo ok", strings.NewReader(""))
	ctx := gateway.WithHooks(t.Context(), gateway.SessionHooks{RefreshCredential: func(context.Context) (gateway.Secret, error) {
		return gateway.Secret{Kind: kind, Value: fresh}, nil
	}})
	return s, ctx, conns, stdout
}

// A target refusing the credential gets one more login, on a new
// connection, with the refetched value; the same value gets none.
func TestSSHConnectorRefetch(t *testing.T) {
	tg := sshtest.StartTarget(t, "new-pass-1", nil)
	s, ctx, conns, stdout := refetchSession(t, tg, "password", []byte("old-pass-1"), []byte("new-pass-1"))
	require.NoError(t, wait(t, serve(ctx, s)))
	require.Equal(t, "ok\n", stdout.String())
	require.EqualValues(t, 2, conns.Load())
	require.Equal(t, "new-pass-1", string(s.Secret.Value))

	s, ctx, conns, _ = refetchSession(t, tg, "password", []byte("old-pass-1"), []byte("old-pass-1"))
	err := wait(t, serve(ctx, s))
	require.ErrorIs(t, err, gateway.ErrTargetAuth)
	require.EqualValues(t, 1, conns.Load(), "the same value is not tried again")

	oldKey, newKey := pemKey(t), pemKey(t)
	signer, err := gossh.ParsePrivateKey(newKey)
	require.NoError(t, err)
	kt := sshtest.StartTarget(t, "", signer.PublicKey())
	s, ctx, conns, stdout = refetchSession(t, kt, "private_key", oldKey, newKey)
	require.NoError(t, wait(t, serve(ctx, s)))
	require.Equal(t, "ok\n", stdout.String())
	require.EqualValues(t, 2, conns.Load())
}

// A refusal without RefreshCredential is the target auth error, one attempt.
func TestSSHConnectorAuthErrorMarked(t *testing.T) {
	tg := sshtest.StartTarget(t, "right-pass", nil)
	addr, conns := countingProxy(t, tg.Addr)
	s := newSession(t, &sshtest.Target{Addr: addr}, gateway.KindExec)
	s.Secret = gateway.Secret{Kind: "password", Value: []byte("wrong-pass")}
	attachExec(s, "echo ok", strings.NewReader(""))
	err := wait(t, serve(t.Context(), s))
	require.ErrorIs(t, err, gateway.ErrTargetAuth)
	require.EqualValues(t, 1, conns.Load())
}

func pemKey(t *testing.T) []byte {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	b, err := gossh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	return pem.EncodeToMemory(b)
}
