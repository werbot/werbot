package sshconnector

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// sdkResource is the ssh resource of tg as a module sees it.
func sdkResource(t *testing.T, tg *sshtest.Target) sdkgw.Resource {
	r := resource(t, tg)
	return sdkgw.Resource{ID: r.ID, Name: r.Name, Type: r.Type, Config: r.Config}
}

// fixedKey accepts only key, as the snapshot pin does; any other key is a mismatch.
func fixedKey(key gossh.PublicKey) gossh.HostKeyCallback {
	return func(_ string, _ net.Addr, k gossh.PublicKey) error {
		if gossh.FingerprintSHA256(k) != gossh.FingerprintSHA256(key) {
			return gateway.ErrHostKeyMismatch
		}
		return nil
	}
}

// countingDial is a net.Dialer that counts its dials.
func countingDial(n *int) func(ctx context.Context, network, addr string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		*n++
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
}

// Dial signs in with the pinned host key through the given dialer, as
// Secret.Username or else the resource login; another host key is a mismatch.
func TestSSHDial(t *testing.T) {
	tg := sshtest.StartTarget(t, "pw", nil)
	r := sdkResource(t, tg)
	var dials int

	client, err := Dial(t.Context(), r, sdkgw.Secret{Kind: "password", Value: []byte("pw")}, fixedKey(tg.HostKey), countingDial(&dials))
	require.NoError(t, err)
	require.Equal(t, "werbot", client.User(), "the resource login")
	out, err := run(t, client, "echo hi")
	require.NoError(t, err)
	require.Equal(t, "hi\n", out)
	require.NoError(t, client.Close())
	require.Equal(t, 1, dials, "the dial goes through the given dialer")

	client, err = Dial(t.Context(), r, sdkgw.Secret{Kind: "password", Value: []byte("pw"), Username: "rot"}, fixedKey(tg.HostKey), countingDial(&dials))
	require.NoError(t, err)
	require.Equal(t, "rot", client.User(), "Secret.Username wins over the resource login")
	require.NoError(t, client.Close())

	other := sshtest.StartTarget(t, "pw", nil)
	_, err = Dial(t.Context(), r, sdkgw.Secret{Kind: "password", Value: []byte("pw")}, fixedKey(other.HostKey), countingDial(&dials))
	require.ErrorIs(t, err, gateway.ErrHostKeyMismatch)

	_, err = Dial(t.Context(), r, sdkgw.Secret{Kind: "password", Value: []byte("bad")}, fixedKey(tg.HostKey), countingDial(&dials))
	require.ErrorIs(t, err, gateway.ErrTargetAuth)

	// A host that also has a host certificate offers the pinned bare key:
	// the pin check passes (the CA target then refuses the password).
	st := newCAStand(t)
	var seen string
	pin := fixedKey(st.hostKey.PublicKey())
	_, err = Dial(t.Context(), sdkResource(t, st.tg), sdkgw.Secret{Kind: "password", Value: []byte("pw")},
		func(addr string, a net.Addr, k gossh.PublicKey) error { seen = k.Type(); return pin(addr, a, k) }, countingDial(&dials))
	require.ErrorIs(t, err, gateway.ErrTargetAuth)
	require.Equal(t, gossh.KeyAlgoED25519, seen, "the bare key, not the certificate")
}

func TestSSHDialPrivateKey(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	block, err := gossh.MarshalPrivateKey(priv, "")
	require.NoError(t, err)
	authorized, err := gossh.NewPublicKey(pub)
	require.NoError(t, err)
	tg := sshtest.StartTarget(t, "", authorized)
	var dials int

	client, err := Dial(t.Context(), sdkResource(t, tg), sdkgw.Secret{Kind: "private_key", Value: pem.EncodeToMemory(block)},
		fixedKey(tg.HostKey), countingDial(&dials))
	require.NoError(t, err)
	require.NoError(t, client.Close())
}

// A refused dial, an ssh_ca credential (it needs a session) and a canceled
// context fail Dial without a client.
func TestSSHDialRefused(t *testing.T) {
	tg := sshtest.StartTarget(t, "pw", nil)
	r := sdkResource(t, tg)
	sec := sdkgw.Secret{Kind: "password", Value: []byte("pw")}

	refuse := func(context.Context, string, string) (net.Conn, error) {
		return nil, fmt.Errorf("%w: loopback", gateway.ErrTargetNotAllowed)
	}
	_, err := Dial(t.Context(), r, sec, fixedKey(tg.HostKey), refuse)
	require.ErrorIs(t, err, gateway.ErrTargetNotAllowed)

	var dials int
	_, err = Dial(t.Context(), r, sdkgw.Secret{Kind: "ssh_ca"}, fixedKey(tg.HostKey), countingDial(&dials))
	require.Error(t, err)
	require.Zero(t, dials, "no dial without an auth method")

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = Dial(ctx, r, sec, fixedKey(tg.HostKey), countingDial(&dials))
	require.True(t, errors.Is(err, context.Canceled), "got %v", err)

	_, err = Dial(t.Context(), sdkgw.Resource{Config: []byte("{")}, sec, fixedKey(tg.HostKey), refuse)
	require.ErrorContains(t, err, "resource config")

	// A dial that never answers ends after 10 s in all.
	synctest.Test(t, func(t *testing.T) {
		hang := func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
		start := time.Now()
		_, err := Dial(t.Context(), r, sec, fixedKey(tg.HostKey), hang)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, 10*time.Second, time.Since(start))
	})
}

// run runs cmd on client and returns its output.
func run(t *testing.T, client *gossh.Client, cmd string) (string, error) {
	t.Helper()
	sess, err := client.NewSession()
	require.NoError(t, err)
	defer sess.Close()
	out, err := sess.Output(cmd)
	return string(out), err
}
