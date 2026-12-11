package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"buf.build/go/protovalidate"
	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
)

const moduleText = "Gateway pool is missing a required module, contact your administrator"

// errModuleMissing is the server's refusal of a session whose required
// module no instance of the pool runs.
var errModuleMissing = connect.NewError(connect.CodeUnavailable, errors.New("required module not available in pool"))

// modulesControl starts sessions like fakeControl that require required.
type modulesControl struct {
	*fakeControl
	required []string
}

func (c modulesControl) StartSession(ctx context.Context, userID, resourceID uuid.UUID, ip netip.Addr, kind Kind, target, command string, classes,
	paths []string, args startArgs) (started, error) {
	st, err := c.fakeControl.StartSession(ctx, userID, resourceID, ip, kind, target, command, classes, paths, args)
	st.Required = c.required
	return st, err
}

// TestStartErrModuleUnavailable: the server's "required module not
// available in pool" is ErrModuleUnavailable, never ErrNotReady; its
// "module check failed", and the text under another code, stay what
// controlErr makes of them.
func TestStartErrModuleUnavailable(t *testing.T) {
	err := startErr(errModuleMissing)
	require.ErrorIs(t, err, ErrModuleUnavailable)
	require.NotErrorIs(t, err, ErrNotReady)

	err = startErr(connect.NewError(connect.CodeUnavailable, errors.New("module check failed")))
	require.ErrorIs(t, err, ErrNotReady)
	require.NotErrorIs(t, err, ErrModuleUnavailable)

	err = startErr(connect.NewError(connect.CodePermissionDenied, errors.New(ErrModuleUnavailable.Error())))
	require.ErrorIs(t, err, ErrDenied)
	require.NotErrorIs(t, err, ErrModuleUnavailable)
}

// TestGatewayModuleUnavailable: a session the server refuses for a missing
// module, and one requiring a module this instance does not run or runs
// unavailable, are refused with the user text on every front and reported
// as module_unavailable denials; a started one ends module_unavailable.
// Denials and ends pass the wire rules.
func TestGatewayModuleUnavailable(t *testing.T) {
	require.Equal(t, moduleText, openText(ErrModuleUnavailable, "db", KindExec, nil))
	require.Equal(t, "error", streamCloseReason(ErrModuleUnavailable), "a web stream closes with error")

	t.Run("server", func(t *testing.T) {
		e := newSSHEnv(t, Config{})
		e.f.with(func(f *fakeControl) { f.startErr = errModuleMissing })
		out, code := sshExec(t, e.client(t, "alice+db"), "ls")
		require.Equal(t, 1, code)
		require.Equal(t, moduleText+"\r\n", out)
		_, err := e.client(t, "alice+tcp").Dial("tcp", "10.0.0.1:80")
		var oce *gossh.OpenChannelError
		require.ErrorAs(t, err, &oce)
		require.Equal(t, gossh.Prohibited, oce.Reason)
		require.Equal(t, moduleText, oce.Message)
		requireModuleDenials(t, e.p, 2)
	})

	t.Run("instance", func(t *testing.T) {
		e := newPipeEnv(t, 10)
		e.p.ctl = modulesControl{fakeControl: e.f, required: []string{"dyncreds"}}
		e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))

		_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
		require.ErrorIs(t, err, ErrModuleUnavailable, "not loaded here")
		e.p.cfg.Modules = []string{"dyncreds"}
		e.p.cfg.Runtime.applyParts(&gatewayv1.Snapshot{FailedParts: []string{"dyncreds"}})
		_, err = e.p.Open(t.Context(), e.req("fake", KindTerminal))
		require.ErrorIs(t, err, ErrModuleUnavailable, "unavailable here")
		require.Zero(t, e.p.active.used(), "the slots are free")
		requireModuleDenials(t, e.p, 2)
		require.Eventually(t, func() bool { return moduleEnds(e.f) == 2 }, 5*time.Second, 5*time.Millisecond, "both started sessions end")

		e.p.cfg.Runtime.applyParts(&gatewayv1.Snapshot{})
		e.p.cfg.Runtime.runCallbacks(t.Context(), &gatewayv1.Snapshot{})
		s, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
		require.NoError(t, err, "positive control: the module runs here")
		e.p.abort(s)
	})
}

// startTunnel answers StartSession with resp.
type startTunnel struct {
	gatewayv1connect.UnimplementedTunnelServiceHandler
	resp *gatewayv1.StartSessionResponse
}

func (f *startTunnel) StartSession(context.Context, *connect.Request[gatewayv1.StartSessionRequest]) (*connect.Response[gatewayv1.StartSessionResponse], error) {
	return connect.NewResponse(f.resp), nil
}

// TestStartSessionStarted: StartSession returns the admin slot and the
// required modules of the answer; without an admin slot Admin is nil.
func TestStartSessionStarted(t *testing.T) {
	f := &startTunnel{resp: &gatewayv1.StartSessionResponse{SessionId: testSessionID.String(),
		Credential:      &gatewayv1.Credential{Kind: "password", Value: []byte("pw")},
		AdminCredential: &gatewayv1.Credential{Kind: "password", Value: []byte("admin-pw"), Username: "wb_admin"},
		RequiredModules: []string{"dyncreds", "secrets"}}}
	c := newWriteTunnel(t, f)
	st, err := c.StartSession(t.Context(), testUserID, uuid.New(), netip.MustParseAddr("192.0.2.7"), KindStream, "db:5432", "", nil, nil, startArgs{})
	require.NoError(t, err)
	require.Equal(t, started{ID: testSessionID, Secret: Secret{Kind: "password", Value: []byte("pw")},
		Admin: &Secret{Kind: "password", Value: []byte("admin-pw"), Username: "wb_admin"}, Required: []string{"dyncreds", "secrets"}}, st)

	f.resp.AdminCredential, f.resp.RequiredModules = nil, nil
	st, err = c.StartSession(t.Context(), testUserID, uuid.New(), netip.MustParseAddr("192.0.2.7"), KindStream, "db:5432", "", nil, nil, startArgs{})
	require.NoError(t, err)
	require.Nil(t, st.Admin)
	require.Empty(t, st.Required)
}

// requireModuleDenials checks that the next heartbeat of p reports n
// module_unavailable denials and passes the wire rules.
func requireModuleDenials(t *testing.T, p *Pipeline, n int) {
	t.Helper()
	hb := p.heartbeat()
	requireValid(t, hb)
	require.Len(t, hb.GetDenials(), n)
	for _, d := range hb.GetDenials() {
		require.Equal(t, "module_unavailable", d.GetReason())
	}
}

// moduleEnds is the number of module_unavailable ends f received that
// pass the wire rules.
func moduleEnds(f *fakeControl) int {
	n := 0
	f.with(func(f *fakeControl) {
		for _, e := range f.ends {
			req := &gatewayv1.EndSessionRequest{SessionId: e.id.String(), Reason: e.reason}
			if e.reason == "module_unavailable" && protovalidate.Validate(req) == nil {
				n++
			}
		}
	})
	return n
}

// A session that requires no module costs no allocation in requireModules
// (Ruling T4b-b).
func TestRequireModulesNoneFree(t *testing.T) {
	e := newPipeEnv(t, 10)
	e.p.cfg.Modules, e.p.cfg.Runtime = []string{"dyncreds"}, NewRuntime(e.reg, slog.New(slog.DiscardHandler))
	require.Zero(t, testing.AllocsPerRun(100, func() { _ = e.p.requireModules(started{}) }))
}
