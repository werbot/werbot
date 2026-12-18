package gateway

import (
	"errors"
	"net/netip"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestOpenHTTPSession(t *testing.T) {
	e := newHTTPEnv(t)
	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err)
	require.NotNil(t, s.HTTP)
	assert.Equal(t, appToken, s.HTTP.Token)
	assert.False(t, s.HTTP.Expires.IsZero())

	assert.Equal(t, [][32]byte{e.hashOf(appToken)}, e.ctl.hashes, "the server gets the SHA-256 of the token")
	require.Len(t, e.ctl.started, 1)
	assert.Equal(t, KindHTTP, e.ctl.kinds[0])
	assert.Equal(t, "https", e.ctl.started[0].Front)
	assert.Equal(t, e.appID, e.ctl.started[0].AppSessionID)
	assert.Equal(t, "querylog", <-e.formats)

	cancel, done := e.run(t, s)
	w := getPath(s.HTTP.Handler, "/")
	assert.Equal(t, "pong", w.Body.String())
	cancel(nil)
	require.NoError(t, <-done)
}

func TestOpenHTTPResourceMismatch(t *testing.T) {
	e := newHTTPEnv(t)
	// positive control: the session of the resource opens it
	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err)
	e.p.abort(s)
	starts := e.ctl.startCalls

	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
		return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.m["rfake"], Expires: time.Now().Add(time.Hour)}, nil
	}
	_, err = e.p.Open(t.Context(), e.req("web"))
	require.ErrorIs(t, err, ErrDenied)
	assert.Equal(t, starts, e.ctl.startCalls, "StartSession is not called")
}

func TestOpenHTTPFailClosed(t *testing.T) {
	e := newHTTPEnv(t)
	ctx := t.Context()

	e.f.with(func(f *fakeControl) { f.policy = nil })
	_, err := e.p.Open(ctx, e.req("web"))
	require.ErrorIs(t, err, ErrNotReady, "no snapshot")
	e.f.setPolicy(compileTest(t, e.m, pipePolicies, nil, res{"rweb", "web", "webapp"}, res{"rbare", "bare", "nohandler"}, res{"rdenied", "denied", "webapp"}))

	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
		return AppSession{}, connect.NewError(connect.CodeUnavailable, errors.New("down"))
	}
	_, err = e.p.Open(ctx, e.req("web"))
	require.ErrorIs(t, err, ErrNotReady, "the server is unreachable")

	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
		return AppSession{}, connect.NewError(connect.CodeNotFound, nil)
	}
	_, err = e.p.Open(ctx, e.req("web"))
	require.ErrorIs(t, err, ErrDenied, "an unknown app session")

	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
		return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.m["rdenied"], Expires: time.Now().Add(time.Hour)}, nil
	}
	_, err = e.p.Open(ctx, e.req("denied"))
	require.ErrorIs(t, err, ErrDenied, "the PDP refuses site.connect")

	_, err = e.p.Open(ctx, e.req("bare"))
	require.ErrorIs(t, err, ErrUnsupportedKind, "a type without Handler")
	_, err = e.p.Open(ctx, e.req("nowhere"))
	require.ErrorIs(t, err, ErrDenied, "an unknown resource")
	assert.Zero(t, e.ctl.startCalls)

	var ok bool
	e.p.ctl, ok = e.f, true // a control plane without app sessions
	require.True(t, ok)
	_, err = e.p.Open(ctx, e.req("web"))
	require.ErrorIs(t, err, ErrNotReady)
}

// The app token never leaves the gateway in a denial or a log.
func TestOpenHTTPTokenNotReported(t *testing.T) {
	e := newHTTPEnv(t)
	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
		return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.m["rfake"]}, nil
	}
	_, err := e.p.Open(t.Context(), e.req("web"))
	require.ErrorIs(t, err, ErrDenied)
	ds := e.p.denials.take()
	require.NotEmpty(t, ds, "the refusal is reported")
	for _, d := range ds {
		assert.NotContains(t, d.String(), appToken)
	}
	assert.NotContains(t, e.log.String(), appToken)
}
