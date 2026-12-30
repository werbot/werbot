package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// holders is how many people have slots.
func (a *activeSessions) holders() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.people)
}

// At the limit a user gets no further session: the server is not asked, no session ends,
// the gateway stays ready and other people come in. The end of one session makes room.
func TestUserLimit(t *testing.T) {
	e := newPipeEnv(t, 10)
	e.p.cfg.MaxSessionsPerUser = 2
	first := e.open(t, "fake", KindTerminal)
	e.open(t, "fake", KindExec)

	for range 3 {
		_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
		require.ErrorIs(t, err, ErrTooManySessions)
	}
	e.f.with(func(f *fakeControl) {
		require.Equal(t, 2, f.startCalls, "the server is not asked for a session")
		require.Empty(t, f.ends, "no session ends")
	})
	require.Equal(t, 2, e.p.active.used(), "a refused one holds no slot")
	require.Empty(t, e.p.denials.take(), "a refusal is no record on the server")
	require.Contains(t, e.metrics(t), `werbot_gateway_sessions_rejected_total{reason="user_limit"} 3`)
	require.Equal(t, 1, strings.Count(e.log.String(), "the user has too many open"))
	ok, reason := e.p.ready()
	require.True(t, ok, reason)

	alice := e.f.user
	e.f.with(func(f *fakeControl) { f.user = User{ID: uuid.New(), Login: "bob", TeamIDs: alice.TeamIDs} })
	_, err := e.p.Open(t.Context(), e.req("fake", KindTerminal))
	require.ErrorIs(t, err, ErrDenied, "bob has a limit of his own, here only the policy refuses him")
	require.Equal(t, 1, e.p.active.holders(), "a refusal by the policy leaves no entry")

	e.f.with(func(f *fakeControl) { f.user = alice })
	e.p.abort(first)
	e.open(t, "fake", KindTerminal)
}

// Every way a session ends or does not begin gives its slot back, and the last one takes
// the entry of the user along.
func TestUserLimitSlotGivenBack(t *testing.T) {
	serve := func(e *pipeEnv, t *testing.T, resource string, f func(context.Context, *Session) error) {
		s := e.open(t, resource, KindTerminal)
		_ = e.p.Run(t.Context(), s, funcConn{typ: resource, kinds: []Kind{KindTerminal}, serve: f})
	}
	refused := func(e *pipeEnv, t *testing.T, resource string, want error) {
		_, err := e.p.Open(t.Context(), e.req(resource, KindTerminal))
		require.ErrorIs(t, err, want)
	}
	for name, use := range map[string]func(*pipeEnv, *testing.T){
		"closed": func(e *pipeEnv, t *testing.T) {
			serve(e, t, "fake", func(context.Context, *Session) error { return nil })
		},
		"target failed": func(e *pipeEnv, t *testing.T) {
			serve(e, t, "fake", func(context.Context, *Session) error { return ErrLoginFailed })
		},
		"panic": func(e *pipeEnv, t *testing.T) {
			serve(e, t, "panicky", func(context.Context, *Session) error { panic("boom") })
		},
		"policy": func(e *pipeEnv, t *testing.T) { refused(e, t, "denied", ErrDenied) },
		"type":   func(e *pipeEnv, t *testing.T) { refused(e, t, "nope", ErrUnsupportedType) },
		"server": func(e *pipeEnv, t *testing.T) {
			e.f.with(func(f *fakeControl) { f.startErr = connect.NewError(connect.CodeUnavailable, errors.New("down")) })
			refused(e, t, "fake", ErrNotReady)
			e.f.with(func(f *fakeControl) { f.startErr = nil })
		},
		"panic in the start": func(e *pipeEnv, t *testing.T) {
			e.f.with(func(f *fakeControl) { f.onStart = func(context.Context) { panic("boom") } })
			require.Panics(t, func() { _, _ = e.p.Open(t.Context(), e.req("fake", KindTerminal)) })
			e.f.with(func(f *fakeControl) { f.onStart = nil })
		},
		"panic in the recording": func(e *pipeEnv, t *testing.T) {
			rec := e.p.cfg.Recording
			e.p.cfg.Recording = func(uuid.UUID, int, int, string) RecordingSink { panic("boom") }
			require.Panics(t, func() { _, _ = e.p.Open(t.Context(), e.req("fake", KindTerminal)) })
			e.p.cfg.Recording = rec
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newPipeEnv(t, 10)
			e.p.cfg.MaxSessionsPerUser = 1
			for range 2 { // with a slot left behind the second one is refused at the limit
				use(e, t)
			}
			require.Zero(t, e.p.active.holders())
			require.Zero(t, e.p.active.used())
			e.open(t, "fake", KindTerminal)
		})
	}

	t.Run("drain", func(t *testing.T) {
		e := newPipeEnv(t, 10)
		e.p.cfg.MaxSessionsPerUser = 1
		s := e.open(t, "blocker", KindExec)
		c, _ := LookupConnector("blocker")
		ran := make(chan struct{})
		go func() { defer close(ran); _ = e.p.Run(t.Context(), s, c) }()
		e.p.drain(0)
		<-ran
		require.Zero(t, e.p.active.holders())
	})
}

// closingSink is a recording that runs onClose at its end.
type closingSink struct {
	nopSink
	onClose func()
}

func (s closingSink) Close(context.Context) error { s.onClose(); return nil }

// The slot is held until the end of the session and its recording are in the spool: what
// waits for the disk holds memory too.
func TestUserLimitHoldsEndingSession(t *testing.T) {
	e := newPipeEnv(t, 10)
	e.p.cfg.MaxSessionsPerUser = 1
	var during error
	e.p.cfg.Recording = func(uuid.UUID, int, int, string) RecordingSink {
		return closingSink{onClose: func() { _, during = e.p.Open(context.Background(), e.req("fake", KindTerminal)) }}
	}
	e.p.abort(e.open(t, "fake", KindTerminal))
	require.ErrorIs(t, during, ErrTooManySessions)
	require.Zero(t, e.p.active.holders())
}

// 0 is no limit.
func TestUserLimitOff(t *testing.T) {
	e := newPipeEnv(t, 3)
	for range 3 {
		e.open(t, "fake", KindExec)
	}
	_, err := e.p.Open(t.Context(), e.req("fake", KindExec))
	require.ErrorIs(t, err, ErrBusy)
}

// The limit holds when sessions of a user begin and end at the same time.
func TestUserLimitConcurrent(t *testing.T) {
	const limit = 3
	a := newActiveSessions(metrics.NewRegistry().Gauge("g", ""), slog.New(slog.DiscardHandler))
	users := []User{{ID: uuid.New()}, {ID: uuid.New()}}
	var mu sync.Mutex
	held, most, refused := map[uuid.UUID]int{}, 0, 0
	count := func(id uuid.UUID, d int) {
		mu.Lock()
		defer mu.Unlock()
		held[id] += d
		most = max(most, held[id])
	}
	var wg sync.WaitGroup
	for i := range 64 {
		u := users[i%len(users)]
		wg.Go(func() {
			for range 200 {
				assert.NoError(t, a.reserve(1000))
				if a.takeFor(u, limit) != nil {
					mu.Lock()
					refused++
					mu.Unlock()
					a.release(uuid.Nil)
					continue
				}
				count(u.ID, 1)
				runtime.Gosched()
				count(u.ID, -1)
				a.release(u.ID)
			}
		})
	}
	wg.Wait()
	require.Equal(t, limit, most)
	require.NotZero(t, refused)
	require.Zero(t, a.holders())
	require.Zero(t, a.used())
}

// The log names a user at the limit once a minute, whatever they try.
func TestUserLimitLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		log := &syncBuffer{}
		a := newActiveSessions(metrics.NewRegistry().Gauge("g", ""), slog.New(slog.NewTextHandler(log, nil)))
		alice, bob := User{ID: uuid.New(), Login: "alice"}, User{ID: uuid.New(), Login: "bob"}
		try := func(u User, refusals int) {
			for range refusals {
				require.ErrorIs(t, a.takeFor(u, 1), ErrTooManySessions)
			}
		}
		require.NoError(t, a.takeFor(alice, 1))
		require.NoError(t, a.takeFor(bob, 1))
		lines := func(login string) int { return strings.Count(log.String(), "user="+login) }
		try(alice, 1000)
		try(bob, 1)
		require.Equal(t, [2]int{1, 1}, [2]int{lines("alice"), lines("bob")})
		time.Sleep(time.Minute - time.Millisecond)
		try(alice, 1000)
		require.Equal(t, 1, lines("alice"))
		time.Sleep(time.Millisecond)
		try(alice, 1000)
		require.Equal(t, 2, lines("alice"))
		require.Contains(t, log.String(), fmt.Sprintf("user_id=%s user=alice limit=1", alice.ID))
	})
}

// A child is a session of the user of its parent.
func TestUserLimitChild(t *testing.T) {
	e := newChildEnv(t)
	e.p.cfg.MaxSessionsPerUser = 2
	_, _, end := e.child(t, &syncBuffer{})
	_, _, _, err := e.parent.Child(t.Context(), anExec)
	require.ErrorIs(t, err, ErrTooManySessions)
	end(nil)
	_, _, end = e.child(t, &syncBuffer{})
	end(nil)
	require.Equal(t, 1, e.p.active.used())
}

// Each front tells the user what to do.
func TestUserLimitTexts(t *testing.T) {
	t.Run("ssh", func(t *testing.T) {
		e := newSSHEnv(t, Config{MaxSessionsPerUser: 1})
		c := e.client(t, "alice+blocker")
		s, err := c.NewSession()
		require.NoError(t, err)
		require.NoError(t, s.Shell())
		require.Eventually(t, func() bool { return e.startCalls() == 1 }, 2*time.Second, 10*time.Millisecond)
		const text = "You have too many open sessions on this gateway, close some and try again"
		out, code := run(t, e.client(t, "alice+db"), false, "uptime")
		require.Equal(t, text+"\r\n", out)
		require.Equal(t, 1, code)
		_, err = c.Dial("tcp", "10.0.0.5:5432") // a forwarded port, as of a database client
		require.ErrorContains(t, err, text)
		require.Equal(t, 1, e.startCalls())
	})
	t.Run("https", func(t *testing.T) {
		e := newHTTPSEnv(t, nil)
		e.p.cfg.MaxSessionsPerUser = 1
		resp, _ := e.get(t, "/", appToken)
		require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the app answers")
		resp, body := e.get(t, "/", "app-token-second")
		require.Equal(t, http.StatusForbidden, resp.StatusCode, "kubectl shows the text of a 403 only")
		require.Equal(t, "werbot: you have too many open sessions on this gateway, close some and try again\n", body)
		resp, _ = e.get(t, "/", appToken)
		require.Equal(t, http.StatusOK, resp.StatusCode, "the open session goes on")
	})
	t.Run("web terminal", func(t *testing.T) { require.Equal(t, "user_limit", streamCloseReason(ErrTooManySessions)) })
}
