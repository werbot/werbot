package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// refused opens a child and returns its refusal.
func (e *childEnv) refused(t *testing.T, r ChildRequest) error {
	t.Helper()
	ctx, s, end, err := e.parent.Child(t.Context(), r)
	require.Error(t, err)
	assert.Nil(t, ctx)
	assert.Nil(t, s)
	assert.Nil(t, end)
	assert.Equal(t, 1, e.p.active.used(), "a refused child takes no slot")
	return err
}

var anExec = ChildRequest{Kind: KindExec, Command: "id"}

// The policy decides a child again, with its own kind.
func TestChildDeniedByPolicy(t *testing.T) {
	e := newChildEnv(t)
	_, _, end := e.child(t, &syncBuffer{})
	end(nil)
	e.setPolicies(t, pipePolicies+`forbid (principal, action, resource) when { context.kind == "exec" };`)
	starts := len(e.ctl.childStarts())
	require.ErrorIs(t, e.refused(t, anExec), ErrDenied)
	assert.Len(t, e.ctl.childStarts(), starts, "StartSession is not called")
	ds := e.p.denials.take()
	require.Len(t, ds, 1, "the refusal is reported")
	assert.Equal(t, [2]string{"exec", e.f.user.ID.String()}, [2]string{ds[0].GetKind(), ds[0].GetUserId()})

	_, _, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindTerminal, Command: "sh"})
	require.NoError(t, err, "positive control: another kind")
	end(nil)
	for _, kind := range []Kind{KindStream, KindDatagram, KindHTTP, ""} {
		require.ErrorIs(t, e.refused(t, ChildRequest{Kind: kind}), ErrUnsupportedKind, string(kind))
	}
}

// A child takes a slot and is recorded: it needs both a free slot and room in
// the spool, and a draining gateway opens none.
func TestChildBusyAndSpool(t *testing.T) {
	e := newChildEnv(t)
	e.p.cfg.MaxSessions = 2
	_, _, end := e.child(t, &syncBuffer{})
	assert.Equal(t, 2, e.p.active.used())
	_, _, _, err := e.parent.Child(t.Context(), anExec)
	require.ErrorIs(t, err, ErrBusy)
	end(nil)

	e.p.cfg.SpoolMax = 100
	e.f.with(func(f *fakeControl) { f.upErr = errDown })
	require.NoError(t, e.p.spool.Append(uuid.New(), 0, make([]byte, 32), make([]byte, 100)))
	require.ErrorIs(t, e.refused(t, anExec), ErrSpoolMax)
	e.p.cfg.SpoolMax = 1 << 20
	_, _, end = e.child(t, &syncBuffer{})
	end(nil)

	e.p.active.startDrain()
	require.ErrorIs(t, e.refused(t, anExec), ErrNotReady)
}

// Only http and stream sessions open children, and a child opens none.
func TestChildHasNoChild(t *testing.T) {
	e := newChildEnv(t)
	require.NotNil(t, e.parent.Child)
	_, s, _ := e.child(t, &syncBuffer{})
	assert.Nil(t, s.Child)

	p := newPipeEnv(t, 10)
	for kind, has := range map[Kind]bool{KindStream: true, KindTerminal: false, KindExec: false} {
		r := p.req("fake", kind)
		if kind == KindStream {
			r = p.streamReq("fake")
		}
		s, err := p.p.Open(t.Context(), r)
		require.NoError(t, err)
		var got bool
		conn := funcConn{typ: "fake", serve: func(_ context.Context, s *Session) error { got = s.Child != nil; return nil }}
		require.NoError(t, p.p.Run(t.Context(), s, conn))
		assert.Equal(t, has, got, string(kind))
	}
}

// The gates see a child as the session it is, before it starts; one that
// refuses it ends the child and leaves the parent.
func TestChildGate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  Kind
		waits bool
	}{{"at once", KindExec, false}, {"after a wait", KindTerminal, true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newChildEnv(t)
			var out syncBuffer
			var shown bool // read after the refusal
			admit := func(ctx context.Context, ctl sdkgw.GateControl) error {
				if tc.waits {
					ctl.Wait("hold on")
					for !shown && ctx.Err() == nil {
						shown = strings.Contains(out.String(), "hold on")
						runtime.Gosched()
					}
				}
				ctl.Terminate("not now")
				return nil
			}
			g := &testGate{on: "web", admit: startFollow}
			e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
			e.p.cfg.Runtime.AddGate(g.gate())
			_, _, end := e.child(t, &syncBuffer{})
			end(nil)
			applied, _, _ := g.seen()
			require.Len(t, applied, 1)
			assert.Equal(t, "exec", applied[0].Kind)

			g.mu.Lock()
			g.admit = admit
			g.mu.Unlock()
			err := e.refused(t, ChildRequest{Kind: tc.kind, Command: "id", Stdout: &out})
			require.ErrorIs(t, err, ErrGateDenied)
			assert.Equal(t, tc.waits, shown, "the client read the wait: the child was served and held")
			assert.Equal(t, "not now", err.Error())
			assert.True(t, e.inHeartbeat(e.parent.ID))
			var ends []string
			require.Eventually(t, func() bool {
				e.f.with(func(f *fakeControl) {
					ends = nil
					for _, c := range f.ends {
						ends = append(ends, c.reason)
					}
				})
				return len(ends) == 2
			}, 2*time.Second, time.Millisecond)
			assert.ElementsMatch(t, []string{"closed", "gate_denied"}, ends)
		})
	}
}

// The target is cut to its bound between two characters, the command is whole.
func TestChildTargetBounded(t *testing.T) {
	e := newChildEnv(t)
	target, command := "a"+strings.Repeat("é", 200), "run "+strings.Repeat("é", 200)
	_, s, end, err := e.parent.Child(t.Context(), ChildRequest{Kind: KindExec, Target: target, Command: command})
	require.NoError(t, err)
	end(nil)
	got := e.ctl.childStarts()[0]
	assert.Len(t, got.target, 299)
	assert.True(t, utf8.ValidString(got.target))
	assert.True(t, strings.HasPrefix(target, got.target))
	assert.Equal(t, got.target, s.Target)
	assert.Equal(t, command, got.command)
}

// A child has no credential of its own: no issuer runs for it, although the
// modules it requires must be here, and none that is reached the client.
func TestChildRunsNoIssuer(t *testing.T) {
	e := newChildEnv(t)
	is := &testIssuer{feature: "dyn", types: []string{"webapp"}, secret: sdkgw.Secret{Kind: "password", Value: []byte(issuedMarker)}}
	e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
	e.p.cfg.Runtime.AddIssuer(is.issuer())
	e.p.cfg.Modules, e.ctl.required = []string{"dyn"}, []string{"dyn"}
	_, _, end := e.child(t, &syncBuffer{})
	end(nil)
	assert.Empty(t, is.sessions)
	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err)
	e.p.abort(s)
	assert.Len(t, is.sessions, 1, "positive control: a session without a parent")

	e.ctl.required = []string{"other"}
	require.ErrorIs(t, e.refused(t, anExec), ErrModuleUnavailable)
}

// The output of a child is masked and filtered as that of any exec: the
// credential the parent has does not reach the client.
func TestChildOutputMaskedAndFiltered(t *testing.T) {
	e := newChildEnv(t)
	e.parent.Secret = Secret{Kind: "password", Value: []byte("Secret-Value!")}
	e.f.with(func(f *fakeControl) { f.policy.maskOutput = "all" })
	write := func() (client string, recorded []string) {
		var out syncBuffer
		_, s, end := e.child(t, &out)
		_, _ = s.Exec.Stdout.Write([]byte("pw=Secret-Value! card 4111\n"))
		end(nil)
		return out.String(), e.cast(s.ID).seen()
	}
	client, recorded := write()
	assert.Equal(t, "pw=[masked] card 4111\n", client)
	assert.Equal(t, []string{"o:pw=Secret-Value! card 4111\n"}, recorded, "the recording keeps the original, as for any exec")

	spy := &filterSpy{}
	spy.set(func(context.Context) (sdk.SessionFilter, error) { return &digitFilter{}, nil })
	e.p.cfg.Runtime = NewRuntime(e.reg, slog.New(slog.DiscardHandler))
	e.p.cfg.Runtime.AddOutputFilter(spy.filter())
	client, recorded = write()
	assert.Equal(t, "pw=[masked] card ####\n", client)
	assert.Equal(t, []string{"o:pw=[masked] card ####\n"}, recorded, "only once, and filtered")
}

// What a kubeconfig holds is masked in the output of a child, not only the whole
// file, which no command prints.
func TestChildOutputMasksKubeconfig(t *testing.T) {
	token := "opaque-" + uuid.NewString()
	certPEM, keyPEM := clientPair(t)
	b64 := base64.StdEncoding.EncodeToString
	for name, tc := range map[string]struct{ user, value string }{
		"token":      {`"token":"` + token + `"`, token},
		"client key": {`"client-certificate-data":"` + b64(certPEM) + `","client-key-data":"` + b64(keyPEM) + `"`, b64(keyPEM)},
	} {
		t.Run(name, func(t *testing.T) {
			e := newChildEnv(t)
			e.parent.Secret = kubeconfigSecret(tc.user)
			e.f.with(func(f *fakeControl) { f.policy.maskOutput = "all" })
			var out syncBuffer
			_, s, end := e.child(t, &out)
			_, _ = s.Exec.Stdout.Write([]byte("it is " + tc.value + ".\n"))
			end(nil)
			assert.True(t, out.String() == "it is [masked].\n", "the client read it") // no value in a failure
		})
	}
}

// A parent the server no longer has open reads clearly, and nobody was denied
// access: no denial is reported. Any other refusal is what it is for a session.
func TestChildStartRefused(t *testing.T) {
	e := newChildEnv(t)
	for name, tc := range map[string]struct {
		err  error
		want error
	}{
		"the parent ended":     {connect.NewError(connect.CodeNotFound, errors.New("not found: parent session not found")), ErrParentEnded},
		"another not found":    {connect.NewError(connect.CodeNotFound, errors.New("resource not found")), ErrDenied},
		"the server is away":   {connect.NewError(connect.CodeUnavailable, errors.New("down")), ErrNotReady},
		"a run past its limit": {connect.NewError(connect.CodeFailedPrecondition, errors.New("agent limit exceeded")), ErrAgentLimit},
	} {
		e.ctl.err = tc.err
		err := e.refused(t, anExec)
		require.ErrorIs(t, err, tc.want, name)
		denials := e.p.denials.take()
		if tc.want == ErrParentEnded {
			assert.Equal(t, tc.want.Error(), err.Error(), "the client reads it")
			assert.Empty(t, denials)
		}
		if tc.want == ErrDenied {
			assert.Len(t, denials, 1, "positive control")
		}
	}
	assert.Empty(t, denialReason(ErrChildUnsupported))
}
