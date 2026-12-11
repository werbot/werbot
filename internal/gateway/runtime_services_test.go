package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	sshv1 "github.com/werbot/werbot/gen/werbot/connector/ssh/v1"
	"github.com/werbot/werbot/internal/gateway/sshtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// sshRes is the snapshot resource "target" of type ssh at addr with
// config version 42; fp is its pinned host key (empty: none).
func sshRes(t *testing.T, id uuid.UUID, addr, fp string, certRequired bool) *gatewayv1.Resource {
	t.Helper()
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	p, err := strconv.ParseUint(port, 10, 16)
	require.NoError(t, err)
	cfg, err := protojson.Marshal(&sshv1.Config{Host: host, Port: uint32(p), Login: "werbot", HostCertRequired: certRequired})
	require.NoError(t, err)
	return &gatewayv1.Resource{Id: id.String(), Name: "target", Type: "ssh", ConfigJson: cfg, HostKeySha256: fp, ConfigVersion: 42}
}

// setSnapshot makes s, compiled, the policy of f.
func setSnapshot(t *testing.T, f *fakeControl, s *gatewayv1.Snapshot) {
	t.Helper()
	p, err := CompilePolicy(s)
	require.NoError(t, err)
	f.setPolicy(p)
}

// boundRuntime is a Runtime bound to a new pipeline over ctl with cfg.
func boundRuntime(t *testing.T, ctl control, cfg Config) (*Runtime, *Pipeline) {
	t.Helper()
	p := newPipeline(ctl, cfg, slog.New(slog.DiscardHandler))
	t.Cleanup(p.stopNow)
	rt := NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))
	rt.bindPipeline(p)
	return rt, p
}

// credControl answers GetProbeCredential with sec, version 7, or err, and
// records the calls.
type credControl struct {
	*fakeControl
	sec  Secret
	err  error
	asks []credAsk
}

func (c *credControl) GetProbeCredential(_ context.Context, id uuid.UUID, config int64, slot string) (Secret, int64, error) {
	c.asks = append(c.asks, credAsk{id, config, slot})
	return c.sec, 7, c.err
}

// Before the pipeline is bound every service is not ready; Owner is true
// until the pool is known.
func TestRuntimeServicesNotReady(t *testing.T) {
	for _, rt := range []*Runtime{nil, NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))} {
		_, ok := rt.Resource(uuid.New())
		require.False(t, ok)
		_, _, err := rt.Credential(t.Context(), uuid.New(), "primary")
		require.ErrorIs(t, err, ErrNotReady)
		_, err = rt.DialTarget(t.Context(), "tcp", "192.0.2.1:22")
		require.ErrorIs(t, err, ErrNotReady)
		require.ErrorIs(t, rt.HostKeyCallback(uuid.New())("192.0.2.1:22", nil, newHostKey(t)), ErrNotReady)
		require.True(t, rt.Owner(uuid.New()))
	}
}

// Resource is the resource of the current snapshot as a module sees it,
// MaxDuration the gateway's when the resource sets none.
func TestRuntimeResource(t *testing.T) {
	f := &fakeControl{connected: true}
	rt, _ := boundRuntime(t, f, Config{MaxDuration: time.Hour})
	id := uuid.New()
	r := sshRes(t, id, "10.0.0.5:22", "", false)
	setSnapshot(t, f, &gatewayv1.Snapshot{Resources: []*gatewayv1.Resource{r}})

	got, ok := rt.Resource(id)
	require.True(t, ok)
	require.Equal(t, sdkgw.Resource{ID: id, Name: "target", Type: "ssh", Config: r.GetConfigJson(), MaxDuration: time.Hour,
		Category: "servers", Kinds: []string{"terminal", "exec", "stream"}}, got)
	config := string(r.GetConfigJson())
	got.Config[0] = 'x'
	again, _ := rt.Resource(id)
	require.Equal(t, config, string(again.Config), "a copy: the module cannot change the snapshot")

	r.MaxDuration = durationpb.New(time.Minute)
	setSnapshot(t, f, &gatewayv1.Snapshot{Resources: []*gatewayv1.Resource{r}})
	got, _ = rt.Resource(id)
	require.Equal(t, time.Minute, got.MaxDuration)

	_, ok = rt.Resource(uuid.New())
	require.False(t, ok, "not in the snapshot")
	setSnapshot(t, f, &gatewayv1.Snapshot{})
	_, ok = rt.Resource(id)
	require.False(t, ok, "gone with the next snapshot")
}

// Credential asks the control plane for the slot with the snapshot's config
// version, resolves a reference and maps NotFound to sdk.ErrNotFound.
func TestRuntimeCredential(t *testing.T) {
	f := &fakeControl{connected: true}
	ctl := &credControl{fakeControl: f, sec: Secret{Kind: "password", Value: []byte("pw"), Username: "admin"}}
	rt, p := boundRuntime(t, ctl, Config{})
	id := uuid.New()
	setSnapshot(t, f, &gatewayv1.Snapshot{Resources: []*gatewayv1.Resource{sshRes(t, id, "10.0.0.5:22", "", false)}})

	sec, v, err := rt.Credential(t.Context(), id, "admin")
	require.NoError(t, err)
	require.Equal(t, sdkgw.Secret{Kind: "password", Value: []byte("pw"), Username: "admin"}, sec)
	require.Equal(t, int64(7), v)
	require.Equal(t, []credAsk{{id, 42, "admin"}}, ctl.asks)

	ctl.err = connect.NewError(connect.CodeNotFound, errors.New("no credential"))
	_, _, err = rt.Credential(t.Context(), id, "primary")
	require.ErrorIs(t, err, sdk.ErrNotFound)
	ctl.err = connect.NewError(connect.CodeUnavailable, errors.New("down"))
	_, _, err = rt.Credential(t.Context(), id, "primary")
	require.Error(t, err)
	require.NotErrorIs(t, err, sdk.ErrNotFound)

	_, _, err = rt.Credential(t.Context(), uuid.New(), "primary")
	require.ErrorIs(t, err, sdk.ErrNotFound, "a resource outside the snapshot")
	require.Len(t, ctl.asks, 3, "no call for it")

	useRef(t, p, f, testRef, "resolved")
	sec, v, err = rt.Credential(t.Context(), id, "primary")
	require.NoError(t, err)
	require.Equal(t, "resolved", string(sec.Value))
	require.Equal(t, int64(7), v)
}

// Owner is the single prober of the key in the pool: across instances
// exactly one owns each key, the one probers names first.
func TestRuntimeOwnerRendezvous(t *testing.T) {
	pool := []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	rts := make([]*Runtime, len(pool))
	for i, self := range pool {
		tc := newTunnelClient(state{InstanceID: self}, nil, nil, metrics.NewRegistry(), slog.New(slog.DiscardHandler))
		rts[i] = NewRuntime(metrics.NewRegistry(), slog.New(slog.DiscardHandler))
		rts[i].bind(tc)
		require.True(t, rts[i].Owner(uuid.New()), "before the pool is known")
		tc.pool.Store(&pool)
	}
	for range 100 {
		key := uuid.New()
		var owners []uuid.UUID
		for i, rt := range rts {
			if rt.Owner(key) {
				owners = append(owners, pool[i])
			}
		}
		require.Equal(t, probers(key, pool, 1), owners)
	}
}

// The embedded gateway's DialTarget refuses loopback and the server's
// database hosts like a session dial; a standalone gateway dials them.
func TestRuntimeDialTargetGuard(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })

	embedded, _ := boundRuntime(t, &fakeControl{connected: true}, Config{DenyLocalTargets: true, DenyHosts: []string{"192.0.2.1"}})
	for _, addr := range []string{ln.Addr().String(), "192.0.2.1:5432", "169.254.169.254:80"} {
		_, err := embedded.DialTarget(t.Context(), "tcp", addr)
		require.ErrorIs(t, err, ErrTargetNotAllowed, addr)
	}

	standalone, _ := boundRuntime(t, &fakeControl{connected: true}, Config{})
	conn, err := standalone.DialTarget(t.Context(), "tcp", ln.Addr().String())
	require.NoError(t, err)
	require.NoError(t, conn.Close())
}

// handshakeWith signs in to tg with rt's host key check of resource id.
func handshakeWith(t *testing.T, rt *Runtime, id uuid.UUID, tg *sshtest.Target) error {
	t.Helper()
	c, err := gossh.Dial("tcp", tg.Addr, &gossh.ClientConfig{User: "werbot", Auth: []gossh.AuthMethod{gossh.Password(tg.Password)},
		HostKeyCallback: rt.HostKeyCallback(id), Timeout: 5 * time.Second})
	if err == nil {
		_ = c.Close()
	}
	return err
}

// A module never trusts on first use: a host key the snapshot does not pin
// is refused and nothing is pinned through the server.
func TestSSHDialNeedsPin(t *testing.T) {
	f := &fakeControl{connected: true}
	rt, _ := boundRuntime(t, f, Config{})
	tg := sshtest.StartTarget(t, "pw", nil)
	id := uuid.New()
	setSnapshot(t, f, &gatewayv1.Snapshot{Resources: []*gatewayv1.Resource{sshRes(t, id, tg.Addr, "", false)}})

	err := handshakeWith(t, rt, id, tg)
	require.ErrorIs(t, err, ErrHostKeyMismatch)
	require.ErrorContains(t, err, "host key not pinned")
	f.with(func(f *fakeControl) { require.Empty(t, f.pins, "no PinHostKey call") })
}

// HostKeyCallback checks the snapshot current at the call: the pinned key,
// or with host_cert_required a host certificate (the pin does not count).
func TestRuntimeHostKeyCallback(t *testing.T) {
	f := &fakeControl{connected: true}
	rt, _ := boundRuntime(t, f, Config{})
	tg := sshtest.StartTarget(t, "pw", nil)
	id := uuid.New()
	pin := func(fp string, certRequired bool) {
		setSnapshot(t, f, &gatewayv1.Snapshot{Resources: []*gatewayv1.Resource{sshRes(t, id, tg.Addr, fp, certRequired)}})
	}

	pin(gossh.FingerprintSHA256(tg.HostKey), false)
	require.NoError(t, handshakeWith(t, rt, id, tg))

	pin(gossh.FingerprintSHA256(newHostKey(t)), false)
	require.ErrorIs(t, handshakeWith(t, rt, id, tg), ErrHostKeyMismatch, "another key pinned")

	pin(gossh.FingerprintSHA256(tg.HostKey), true)
	err := handshakeWith(t, rt, id, tg)
	require.ErrorIs(t, err, ErrHostKeyMismatch)
	require.ErrorIs(t, err, ErrHostCertRequired, "a bare key where a host certificate is required")

	require.ErrorIs(t, handshakeWith(t, rt, uuid.New(), tg), ErrHostKeyMismatch, "a resource outside the snapshot")
	f.with(func(f *fakeControl) { require.Empty(t, f.pins) })
}
