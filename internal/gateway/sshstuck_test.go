package gateway

import (
	"context"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

const stuckLine = "the client holds a session that is over"

// typeOf is the resource type that opens a session of kind.
func typeOf(kind string) string {
	if kind == "sftp" {
		return "ssh"
	}
	return "flood"
}

// requireFreed waits for the end of the only session of e with reason: its slot
// is free and the server has its end.
func (e *sshEnv) requireFreed(t *testing.T, id uuid.UUID, reason string) {
	t.Helper()
	require.Eventually(t, func() bool { return e.p.active.used() == 0 }, 10*time.Second, 5*time.Millisecond, "the slot is taken")
	requireEnds(t, e.f, id, reason)
}

// A client that stopped, its TCP connection alive, holds no session of any kind
// past its end.
func TestStuckClient(t *testing.T) {
	for kind := range openKinds {
		t.Run(kind, func(t *testing.T) {
			e := floodSSH(t, Config{}, typeOf(kind))
			c, transport := e.deafClient(t)
			id := e.flooded(t, c, kind)
			transport.deaf.Store(true)
			e.p.active.Terminate(id, "terminated")
			e.requireFreed(t, id, "terminated")
			assert.Equal(t, 1, strings.Count(e.log.String(), stuckLine), "%s", e.log.String())
			assert.Contains(t, e.log.String(), id.String())
		})
	}
}

// requireKept checks that a client keeps its n sessions, so its connection too,
// past the grace.
func (e *sshEnv) requireKept(t *testing.T, n int) {
	t.Helper()
	require.Never(t, func() bool { return e.p.active.used() != n }, 3*stuckGraceTest, stuckGraceTest/4, "a session is gone")
	assert.NotContains(t, e.log.String(), stuckLine)
}

// A stopped client loses every session and its connection when its access is
// revoked.
func TestStuckClientRevoked(t *testing.T) {
	e := floodSSH(t, Config{}, "flood")
	c, transport := e.deafClient(t)
	e.opened(t, func() { startCommand(t, c, false, "wait") })
	id := e.flooded(t, c, "stream")
	transport.deaf.Store(true)
	e.f.setPolicy(compileTest(t, e.m, sshPolicies+`forbid (principal, action, resource);`, nil, res{"rflood", "flood", "flood"}))
	e.p.reevaluate(time.Now(), true)
	e.requireFreed(t, id, "access_revoked")
	assert.Contains(t, e.log.String(), stuckLine)
}

// A limit costs a stopped client nothing but the session: that one keeps its
// slot until the client reads on, the connection stays.
func TestStuckClientLimits(t *testing.T) {
	for reason, later := range map[string]time.Duration{"idle_timeout": 2 * time.Minute, "max_duration": 2 * time.Hour} {
		t.Run(reason, func(t *testing.T) {
			e := floodSSH(t, Config{IdleTimeout: time.Minute, MaxDuration: time.Hour}, "flood")
			c, transport := e.deafClient(t)
			id := e.flooded(t, c, "stream")
			transport.deaf.Store(true)
			e.p.active.expire(time.Now().Add(later))
			e.requireKept(t, 1)
			transport.wake()
			e.requireFreed(t, id, reason)
			_, code := run(t, c, false, "done")
			assert.Zero(t, code, "a new session on the same connection")
		})
	}
}

// An end that took no access away leaves the other sessions of the connection
// alone, however long the client needs for it.
func TestStuckClientKeepsOthers(t *testing.T) {
	setup := func(t *testing.T) (*sshEnv, *gossh.Client, *deafConn) {
		e := floodSSH(t, Config{}, "flood")
		c, transport := e.deafClient(t)
		e.opened(t, func() { startCommand(t, c, false, "wait") })
		return e, c, transport
	}
	requireOther := func(t *testing.T, e *sshEnv, c *gossh.Client, ended uuid.UUID, reason string) {
		t.Helper()
		requireEnds(t, e.f, ended, reason)
		require.Equal(t, 1, e.p.active.used(), "the other session goes on")
		requireAlive(t, c)
		assert.NotContains(t, e.log.String(), stuckLine)
	}
	for _, kind := range []string{"shell", "stream"} {
		t.Run(kind+" of a stopped client", func(t *testing.T) {
			e, c, transport := setup(t)
			id := e.flooded(t, c, kind)
			transport.deaf.Store(true)
			e.p.active.Terminate(id, "idle_timeout")
			e.requireKept(t, 2)
			transport.wake()
			requireOther(t, e, c, id, "idle_timeout")
		})
	}
	t.Run("stream of a slow client", func(t *testing.T) {
		e, c, transport := setup(t)
		id := e.opened(t, func() {
			st, err := c.Dial("tcp", "10.0.0.5:5432")
			require.NoError(t, err)
			transport.slow.Store(true)
			go func() { _, _ = io.Copy(io.Discard, st) }()
		})
		require.Eventually(t, func() bool { return e.p.active.countersOf(id).load()[1] > 1<<20 }, 10*time.Second, 5*time.Millisecond)
		e.p.active.Terminate(id, "max_duration")
		require.Eventually(t, func() bool { return e.p.active.used() < 2 }, 10*time.Second, 5*time.Millisecond)
		transport.slow.Store(false)
		requireOther(t, e, c, id, "max_duration")
	})
	t.Run("forward the user canceled", func(t *testing.T) { // its local target answers nothing
		e, c, _ := setup(t)
		e.opened(t, func() { openKinds["unanswered forward"](t, c) })
		go func() { _, _, _ = c.SendRequest(cancelTCPIPForward, true, gossh.Marshal(fwdMsg{"127.0.0.1", 8082})) }()
		e.requireKept(t, 2)
	})
}

// A client is watched while its session still waits for the gates: it holds a
// wait text larger than its window.
func TestStuckClientGated(t *testing.T) {
	e := floodSSH(t, Config{}, "flood")
	g := &testGate{on: "*", admit: func(ctx context.Context, ctl sdkgw.GateControl) error {
		ctl.Wait(strings.Repeat("x", 3<<20))
		<-ctx.Done()
		return nil
	}}
	e.p.cfg.Runtime = NewRuntime(e.p.cfg.Metrics, e.p.log)
	e.p.cfg.Runtime.AddGate(g.gate())
	c, transport := e.deafClient(t)
	id := e.opened(t, func() { startCommand(t, c, true, "") })
	require.Eventually(t, func() bool { return transport.got.Load() > 1<<20 }, 10*time.Second, time.Millisecond,
		"the text is on its way: a session that is over writes nothing more")
	transport.deaf.Store(true)
	e.p.active.Terminate(id, "terminated")
	e.requireFreed(t, id, "terminated")
	assert.Contains(t, e.log.String(), stuckLine)
}

// A client that lives, but reads nothing of a session, loses that session and
// keeps its connection.
func TestLiveClientKeepsConnection(t *testing.T) {
	for kind := range openKinds {
		if slices.Contains(forwardKinds, kind) {
			continue
		}
		t.Run(kind, func(t *testing.T) {
			e := floodSSH(t, Config{}, typeOf(kind))
			c, _ := e.deafClient(t)
			id := e.flooded(t, c, kind)
			e.p.active.Terminate(id, "terminated")
			e.requireFreed(t, id, "terminated")
			_, code := run(t, c, false, "done")
			assert.Zero(t, code, "a new session on the same connection")
			assert.NotContains(t, e.log.String(), stuckLine)
		})
	}
}

// slowSink is a recording whose first Close waits for release.
type slowSink struct {
	nopSink
	closing chan struct{} // takes one value per Close
	release chan struct{}
	first   *atomic.Bool
}

func (s slowSink) Close(context.Context) error {
	if s.first.CompareAndSwap(true, false) {
		s.closing <- struct{}{}
		<-s.release
	}
	return nil
}

// The ordinary end of a session takes nothing from the others of its
// connection, also when its recording needs longer than the grace.
func TestSlowEndKeepsConnection(t *testing.T) {
	sink := slowSink{closing: make(chan struct{}, 1), release: make(chan struct{}), first: &atomic.Bool{}}
	sink.first.Store(true)
	e := floodSSH(t, Config{Recording: func(uuid.UUID, int, int, string) RecordingSink { return sink }}, "flood")
	c, _ := e.deafClient(t)
	gone := make(chan struct{})
	go func() { defer close(gone); _ = c.Wait() }()
	startCommand(t, c, false, "wait")
	s, err := c.NewSession()
	require.NoError(t, err)
	require.NoError(t, s.Start("done"))
	<-sink.closing
	require.Never(t, func() bool { return closed(gone) }, 4*stuckGraceTest, stuckGraceTest/4, "the connection was closed")
	close(sink.release)
	require.NoError(t, s.Wait())
	require.Equal(t, 1, e.p.active.used(), "the other session goes on")
	requireAlive(t, c)
	assert.NotContains(t, e.log.String(), stuckLine)
}
