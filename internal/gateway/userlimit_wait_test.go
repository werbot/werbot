package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// oneOpening waits for arrived, then checks that the session that is being opened counts
// for its user, who is at the limit of 1.
func oneOpening(t *testing.T, e *pipeEnv, arrived func() bool) {
	t.Helper()
	require.Eventually(t, arrived, 5*time.Second, time.Millisecond)
	require.Equal(t, 1, e.p.active.used())
	require.Equal(t, 1, e.p.active.holders(), "it holds a slot of the gateway and none of the user")
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrTooManySessions)
}

// Whatever a session waits for before it is open, it holds a slot of its user, and
// the end of the wait gives it back.
func TestUserLimitCountsWaits(t *testing.T) {
	forever := func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
	for name, build := range map[string]func(*testing.T) (e *pipeEnv, open func(context.Context) error, arrived func() bool){
		"second factor": func(t *testing.T) (*pipeEnv, func(context.Context) error, func() bool) {
			e, fm := mfaPipe(t, "any")
			r := e.req("blocker", KindTerminal)
			r.MFA = MFAStep{Prompt: func(ctx context.Context, _ string) (string, error) { return "", forever(ctx) }}
			return e, func(ctx context.Context) error { _, err := e.p.Open(ctx, r); return err },
				func() bool { creates, _, _ := fm.calls(); return len(creates) == 1 }
		},
		"approval": func(t *testing.T) (*pipeEnv, func(context.Context) error, func() bool) {
			e, a := newApprovalEnv(t, "")
			return e, func(ctx context.Context) error { _, _, err := e.openWrite(ctx, nil); return err },
				func() bool { return a.waiting() == 1 }
		},
		"output filter": func(t *testing.T) (*pipeEnv, func(context.Context) error, func() bool) {
			spy := &filterSpy{answer: func(ctx context.Context) (sdk.SessionFilter, error) { return nil, forever(ctx) }}
			e := newFilterEnv(t, spy)
			return e, func(ctx context.Context) error { _, err := e.p.Open(ctx, e.req("fake", KindTerminal)); return err },
				func() bool { return spy.asked.Load() == 1 }
		},
		"first bytes of a database client": func(t *testing.T) (*pipeEnv, func(context.Context) error, func() bool) {
			withWaitConn(t)
			e, _ := newGateEnv(t, &testGate{})
			client, server := net.Pipe()
			t.Cleanup(func() { _ = client.Close() })
			accepted := make(chan struct{})
			r := e.streamReq("pre")
			r.Accept = func() (io.ReadWriteCloser, error) { close(accepted); return server, nil }
			return e, func(ctx context.Context) error { _, err := e.p.Open(ctx, r); return err },
				func() bool { return closed(accepted) }
		},
		"start on the server": func(t *testing.T) (*pipeEnv, func(context.Context) error, func() bool) {
			e := newPipeEnv(t, 10)
			called := make(chan struct{})
			e.f.onStart = func(ctx context.Context) { close(called); <-ctx.Done() }
			return e, func(ctx context.Context) error {
				s, err := e.p.Open(ctx, e.req("fake", KindTerminal))
				if err == nil {
					e.p.abort(s)
				}
				return errors.Join(err, ctx.Err())
			}, func() bool { return closed(called) }
		},
		"moderator": func(t *testing.T) (*pipeEnv, func(context.Context) error, func() bool) {
			g := &testGate{on: "fake", admit: func(ctx context.Context, _ sdkgw.GateControl) error { return forever(ctx) }}
			e, _ := newGateEnv(t, g)
			return e, func(ctx context.Context) error { _, err := e.p.Open(ctx, e.req("fake", KindTerminal)); return err },
				func() bool { _, admitted, _ := g.seen(); return len(admitted) == 1 }
		},
	} {
		t.Run(name, func(t *testing.T) {
			e, open, arrived := build(t)
			e.p.cfg.MaxSessionsPerUser = 1
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			over := make(chan error, 1)
			go func() { over <- open(ctx) }()
			oneOpening(t, e, arrived)
			cancel()
			require.Error(t, <-over)
			require.Zero(t, e.p.active.used())
			require.Zero(t, e.p.active.holders())
			require.NotContains(t, e.log.String(), "released twice")
		})
	}
}

// The user of a connection counts before the server is asked again who it is, and at the
// limit it is not asked at all.
func TestUserLimitBeforeTheServerIsAsked(t *testing.T) {
	e := newPipeEnv(t, 10)
	e.p.cfg.MaxSessionsPerUser = 1
	counted := 0
	e.f.onAuth = func() { counted = e.p.active.holders() }
	r := e.req("fake", KindTerminal)
	r.Handshake = &Handshake{User: e.f.user, At: time.Now().Add(-time.Hour)}
	s, err := e.p.Open(t.Context(), r)
	require.NoError(t, err)
	require.Equal(t, 1, counted)
	_, err = e.p.Open(t.Context(), r)
	require.ErrorIs(t, err, ErrTooManySessions)
	require.Len(t, e.f.authCalls, 1)

	e.p.abort(s)
	e.f.authErr = connect.NewError(connect.CodeNotFound, nil) // removed meanwhile
	_, err = e.p.Open(t.Context(), r)
	require.ErrorIs(t, err, ErrDenied)
	require.Zero(t, e.p.active.holders())
	require.Zero(t, e.p.active.used())
}

// silentAuth is a server that does not answer who a user is.
type silentAuth struct {
	*fakeControl
	asked atomic.Int64
}

func (f *silentAuth) AuthenticateUser(ctx context.Context, _ Identity, _ netip.Addr) (User, error) {
	f.asked.Add(1)
	<-ctx.Done()
	return User{}, ctx.Err()
}

// While the server does not answer, a user holds no more slots than the limit.
func TestUserLimitSilentServer(t *testing.T) {
	e := newPipeEnv(t, 3)
	e.p.cfg.MaxSessionsPerUser = 2
	silent := &silentAuth{fakeControl: e.f}
	e.p.ctl = silent
	alice := e.req("fake", KindTerminal)
	alice.Handshake = &Handshake{User: e.f.user, At: time.Now().Add(-time.Hour)}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	over := make(chan error, 2)
	for range 2 {
		go func() { _, err := e.p.Open(ctx, alice); over <- err }()
	}
	require.Eventually(t, func() bool { return silent.asked.Load() == 2 }, 5*time.Second, time.Millisecond)
	_, err := e.p.Open(t.Context(), alice)
	require.ErrorIs(t, err, ErrTooManySessions)
	require.EqualValues(t, 2, silent.asked.Load(), "at the limit the server is not asked")

	bob := e.req("fake", KindTerminal) // he has just signed in
	bob.Handshake = &Handshake{User: User{ID: uuid.New(), Login: "bob"}, At: time.Now()}
	_, err = e.p.Open(t.Context(), bob)
	require.ErrorIs(t, err, ErrDenied, "the policy refuses him, not the gateway as busy")

	cancel()
	require.Error(t, <-over)
	require.Error(t, <-over)
	require.Zero(t, e.p.active.used())
	require.Zero(t, e.p.active.holders())
}

// Each end of the wait for the second factor gives the slot back once.
func TestUserLimitSecondFactorEnds(t *testing.T) {
	tooOften := func(string) (bool, error) { return false, connect.NewError(connect.CodeResourceExhausted, nil) }
	for name, tc := range map[string]struct {
		prompt MFAPrompt
		verify func(string) (bool, error)
		want   error // nil: it panics
	}{
		"no answer":       {prompt: func(ctx context.Context, _ string) (string, error) { <-ctx.Done(); return "", ctx.Err() }, want: ErrMFATimeout},
		"the client left": {prompt: func(context.Context, string) (string, error) { return "", io.EOF }, want: ErrMFARequired},
		"too many codes":  {prompt: func(context.Context, string) (string, error) { return "123456", nil }, verify: tooOften, want: ErrMFATooManyAttempts},
		"panic":           {prompt: func(context.Context, string) (string, error) { panic("boom") }},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e, fm := mfaPipe(t, "any")
				e.p.cfg.MaxSessionsPerUser = 1
				fm.verify = tc.verify
				r := e.req("blocker", KindTerminal)
				r.MFA = MFAStep{Prompt: tc.prompt}
				for range 2 {
					if tc.want == nil {
						require.Panics(t, func() { _, _ = e.p.Open(t.Context(), r) })
					} else {
						_, err := e.p.Open(t.Context(), r)
						require.ErrorIs(t, err, tc.want)
					}
					require.Zero(t, e.p.active.used())
					require.Zero(t, e.p.active.holders())
				}
				require.NotContains(t, e.log.String(), "released twice")
			})
		})
	}
}

// Somebody who opens sessions from the menu and leaves the second factor unanswered takes
// no more slots than the limit, and other people come in.
func TestUserLimitSecondFactorSSH(t *testing.T) {
	var fm *fakeMFA
	e := newSSHEnvWith(t, Config{MaxSessions: 10, MaxSessionsPerUser: 2}, func(p *Pipeline) { fm = withMFA(p) })
	e.setMFARule(t, "rdb", "fake")
	c := e.client(t, "alice") // one sign-in without a resource: the menu
	for range 10 {
		s, err := c.NewSession()
		require.NoError(t, err)
		require.NoError(t, s.RequestPty("xterm", 24, 80, nil))
		in, err := s.StdinPipe()
		require.NoError(t, err)
		require.NoError(t, s.Shell())
		_, err = io.WriteString(in, "2\r") // db, under the rule
		require.NoError(t, err)
	}
	require.Eventually(t, func() bool {
		return strings.Contains((&pipeEnv{reg: e.reg}).metrics(t), `sessions_rejected_total{reason="user_limit"} 8`)
	}, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, 2, e.p.active.used())
	creates, _, _ := fm.calls()
	require.Len(t, creates, 2, "the third gets no challenge")
	bob, err := e.dial("bob+db", e.keys["bob"])
	require.NoError(t, err)
	defer bob.Close() //nolint:errcheck // test
	_, code := run(t, bob, false, "uptime")
	require.Zero(t, code)
}
