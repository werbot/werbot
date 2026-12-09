package sdktest_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"testing"

	"connectrpc.com/connect"
	gliderssh "github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/sdk"
	"github.com/werbot/werbot/sdk/gateway"
	"github.com/werbot/werbot/sdk/sdktest"
)

var _ sdk.GatewayHost = (*sdktest.GatewayHost)(nil)

func TestSDKTestGatewayHost(t *testing.T) {
	h := sdktest.NewGatewayHost(t)
	ctx := context.Background()

	var order []int
	failed := errors.New("callback failed")
	h.OnSnapshot(func(context.Context) error { order = append(order, 1); return nil })
	h.OnSnapshot(func(context.Context) error { order = append(order, 2); return failed })
	h.OnSnapshot(func(context.Context) error { order = append(order, 3); return nil })
	require.ErrorIs(t, h.Snapshot(ctx), failed)
	assert.Equal(t, []int{1, 2}, order, "in order, up to the first error")

	_, err := h.Call(ctx, "dyncreds.lease", nil)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err))
	h.Calls["dyncreds.lease"] = func(req []byte) ([]byte, error) { return append([]byte("re:"), req...), nil }
	got, err := h.Call(ctx, "dyncreds.lease", []byte("x"))
	require.NoError(t, err)
	assert.Equal(t, "re:x", string(got))

	req := []byte("one")
	require.NoError(t, h.Report(ctx, "dyncreds.ended", req))
	req[0] = 'X'
	assert.Equal(t, []sdktest.Report{{Method: "dyncreds.ended", Req: []byte("one")}}, h.Reports, "a copy of req")
	h.ReportErr = errors.New("spool full")
	require.ErrorIs(t, h.Report(ctx, "dyncreds.ended", nil), h.ReportErr)
	assert.Len(t, h.Reports, 1)

	h.Logger().Info("hello", "secret", gateway.Secret{Value: []byte("pw-marker")})
	assert.Contains(t, h.Log.String(), "hello")
	assert.NotContains(t, h.Log.String(), "pw-marker")
	h.Metrics().Counter("c", "C.").Inc()
	assert.True(t, h.Owner(uuid.New()))
	assert.Equal(t, sdk.Grant{}, h.License(sdk.FeatureRotation))
	h.Grants[sdk.FeatureRotation] = sdk.Grant{Enforce: true}
	assert.True(t, h.License(sdk.FeatureRotation).Enforce)
}

func TestSDKTestGatewayHostData(t *testing.T) {
	h := sdktest.NewGatewayHost(t)
	ctx := context.Background()
	id := uuid.New()
	h.Resources[id] = gateway.Resource{ID: id, Type: "postgres", Config: []byte(`{}`)}
	h.Creds[id.String()+"/admin"] = gateway.Secret{Kind: "password", Value: []byte("pw"), Username: "wb_admin"}
	h.Parts["dyncreds"] = []byte("part")

	r, ok := h.Resource(id)
	require.True(t, ok)
	r.Config[0] = 'X'
	again, _ := h.Resource(id)
	assert.Equal(t, `{}`, string(again.Config), "a copy")
	_, ok = h.Resource(uuid.New())
	assert.False(t, ok)

	s, version, err := h.Credential(ctx, id, "admin")
	require.NoError(t, err)
	assert.Equal(t, "wb_admin", s.Username)
	assert.Zero(t, version)
	s.Value[0] = 'X'
	again2, _, _ := h.Credential(ctx, id, "admin")
	assert.Equal(t, "pw", string(again2.Value), "a copy")
	_, _, err = h.Credential(ctx, id, "primary")
	require.ErrorIs(t, err, sdk.ErrNotFound)
	assert.Equal(t, []byte("part"), h.SnapshotPart("dyncreds"))
	assert.Nil(t, h.SnapshotPart("rotation"))

	h.AddCredentialIssuer(nil)
	assert.Len(t, h.Issuers, 1)

	dialed := ""
	h.Dial = func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = addr
		return nil, errors.New("refused")
	}
	_, err = h.DialTarget(ctx, "tcp", "db:5432")
	require.Error(t, err)
	assert.Equal(t, "db:5432", dialed)
}

// TestSDKTestGatewayHostDialSSH: DialSSH signs in to the ssh resource r.ID
// of Resources, with its config (port 22 by default), through Dial, with a
// password or a private key and the login of the secret, else the config's.
func TestSDKTestGatewayHostDialSSH(t *testing.T) {
	_, key, err := ed25519.GenerateKey(nil)
	require.NoError(t, err)
	signer, err := ssh.NewSignerFromKey(key)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(key, "")
	require.NoError(t, err)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &gliderssh.Server{
		Handler:         func(s gliderssh.Session) { _, _ = fmt.Fprint(s, s.User()) },
		PasswordHandler: func(_ gliderssh.Context, pw string) bool { return pw == "pw" },
		PublicKeyHandler: func(_ gliderssh.Context, k gliderssh.PublicKey) bool {
			return bytes.Equal(k.Marshal(), signer.PublicKey().Marshal())
		},
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	h := sdktest.NewGatewayHost(t)
	var dialed []string
	h.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		var d net.Dialer
		return d.DialContext(ctx, network, ln.Addr().String())
	}
	id := uuid.New()
	h.Resources[id] = gateway.Resource{ID: id, Type: "ssh", Config: []byte(`{"host":"srv.internal","login":"root"}`)}
	r := gateway.Resource{ID: id, Type: "ssh", Config: []byte(`{"host":"other.internal","port":2200,"login":"other"}`)}
	who := func(s gateway.Secret) string {
		c, err := h.DialSSH(context.Background(), r, s)
		require.NoError(t, err)
		defer c.Close()
		sess, err := c.NewSession()
		require.NoError(t, err)
		out, err := sess.Output("")
		require.NoError(t, err)
		return string(out)
	}
	assert.Equal(t, "root", who(gateway.Secret{Kind: "password", Value: []byte("pw")}), "the config of Resources, not of r")
	assert.Equal(t, "wb_rot", who(gateway.Secret{Kind: "password", Value: []byte("pw"), Username: "wb_rot"}))
	assert.Equal(t, "root", who(gateway.Secret{Kind: "private_key", Value: pem.EncodeToMemory(block)}))
	assert.Equal(t, []string{"srv.internal:22", "srv.internal:22", "srv.internal:22"}, dialed)
	_, err = h.DialSSH(context.Background(), r, gateway.Secret{Kind: "password", Value: []byte("bad")})
	require.Error(t, err)

	_, err = h.DialSSH(context.Background(), gateway.Resource{ID: uuid.New(), Type: "ssh", Config: r.Config}, gateway.Secret{})
	require.ErrorIs(t, err, sdk.ErrNotFound, "a resource Resources does not list")
	pg := uuid.New()
	h.Resources[pg] = gateway.Resource{ID: pg, Type: "postgres", Config: r.Config}
	_, err = h.DialSSH(context.Background(), h.Resources[pg], gateway.Secret{})
	require.ErrorIs(t, err, sdk.ErrNotFound, "not an ssh resource")
	assert.Len(t, dialed, 4)
}
