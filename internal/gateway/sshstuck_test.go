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
			if slices.Contains(forwardKinds, kind) {
				return // its end closes the connection in any case
			}
			require.Eventually(t, func() bool { return strings.Contains(e.log.String(), stuckLine) }, 2*time.Second, 5*time.Millisecond)
			assert.Equal(t, 1, strings.Count(e.log.String(), stuckLine), "%s", e.log.String())
			assert.Contains(t, e.log.String(), id.String())
		})
	}
}

// A stopped client loses every session when its access is revoked, and then its
// connection.
func TestStuckClientRevoked(t *testing.T) {
	e := floodSSH(t, Config{}, "flood")
	c, transport := e.deafClient(t)
	e.opened(t, func() { startCommand(t, c, false, "wait") })
	id := e.flooded(t, c, "stream")
	transport.deaf.Store(true)
	e.f.setPolicy(compileTest(t, e.m, sshPolicies+`forbid (principal, action, resource);`, nil, res{"rflood", "flood", "flood"}))
	e.p.reevaluate(time.Now(), true)
	e.requireFreed(t, id, "access_revoked")
	require.Eventually(t, func() bool { return strings.Contains(e.log.String(), stuckLine) }, 2*time.Second, 5*time.Millisecond)
}

// A stopped client whose only session ended by a limit keeps its connection for a
// while: once it goes on, it reads what it has and can work on.
func TestStuckClientAfterLimit(t *testing.T) {
	for _, reason := range []string{"idle_timeout", "max_duration"} {
		t.Run(reason, func(t *testing.T) {
			e := floodSSH(t, Config{}, "flood")
			c, transport := e.deafClient(t)
			id := e.flooded(t, c, "exec")
			transport.deaf.Store(true)
			e.p.active.Terminate(id, reason)
			e.requireFreed(t, id, reason)
			time.Sleep(3 * stuckGraceTest)
			transport.wake()
			_, code := run(t, c, false, "done")
			assert.Zero(t, code, "a new session on the same connection")
			time.Sleep(6 * stuckGraceTest) // the whole wait
			requireAlive(t, c)
			assert.NotContains(t, e.log.String(), stuckLine)
		})
	}
}

// Whatever ends the session of a stopped client, the end does not wait for it, and
// the other session of the connection goes on.
func TestStuckClientKeepsOthers(t *testing.T) {
	for kind := range openKinds {
		if slices.Contains(forwardKinds, kind) {
			continue
		}
		for _, reason := range []string{"idle_timeout", "max_duration", "terminated", "access_revoked"} {
			t.Run(kind+" "+reason, func(t *testing.T) {
				var recorded atomic.Int32 // recordings closed
				e := floodSSH(t, Config{Recording: func(uuid.UUID, int, int, string) RecordingSink { return closeSink{closed: &recorded} }}, typeOf(kind))
				c, transport := e.deafClient(t)
				e.opened(t, func() { startCommand(t, c, false, "wait") })
				id := e.flooded(t, c, kind)
				transport.deaf.Store(true)
				e.p.active.Terminate(id, reason)
				e.p.active.Terminate(id, "recording_unavailable") // the first cause wins
				e.requireOther(t, id, reason)
				assert.EqualValues(t, 1, recorded.Load(), "the recording is closed")
				transport.wake()
				requireAlive(t, c)
				assert.NotContains(t, e.log.String(), stuckLine)
			})
		}
	}
}

// closeSink is a recording that counts its Close.
type closeSink struct {
	nopSink
	closed *atomic.Int32
}

func (s closeSink) Close(context.Context) error { s.closed.Add(1); return nil }

// requireOther waits for the end of session id, one of two, while its client still
// holds it.
func (e *sshEnv) requireOther(t *testing.T, id uuid.UUID, reason string) {
	t.Helper()
	require.Eventually(t, func() bool { return e.p.active.used() == 1 }, 10*stuckGraceTest, 5*time.Millisecond, "the slot is taken")
	requireEnds(t, e.f, id, reason)
	require.Equal(t, 1, e.p.active.used(), "the other session goes on")
}

// A forward that the user cancels ends too when its client does not answer for the
// connection at the target.
func TestStuckForwardCanceled(t *testing.T) {
	e := floodSSH(t, Config{}, "flood")
	c, _ := e.deafClient(t)
	e.opened(t, func() { startCommand(t, c, false, "wait") })
	id := e.opened(t, func() { openKinds["unanswered forward"](t, c) })
	require.True(t, sendForward(t, c, cancelTCPIPForward, "127.0.0.1", 8082))
	e.requireOther(t, id, "closed")
	requireAlive(t, c)
	assert.NotContains(t, e.log.String(), stuckLine)
}

// A slow client that reads is not cut: it gets what was on its way, and its
// connection stays.
func TestSlowClientKeepsConnection(t *testing.T) {
	e := floodSSH(t, Config{}, "flood")
	c, transport := e.deafClient(t)
	e.opened(t, func() { startCommand(t, c, false, "wait") })
	var got atomic.Int64
	id := e.opened(t, func() {
		st, err := c.Dial("tcp", "10.0.0.5:5432")
		require.NoError(t, err)
		transport.slow.Store(true)
		go func() { n, _ := io.Copy(io.Discard, st); got.Store(n) }()
	})
	require.Eventually(t, func() bool { return e.down(id) > 1<<20 }, 10*time.Second, 5*time.Millisecond)
	sent := e.down(id)
	e.p.active.Terminate(id, "max_duration")
	e.requireOther(t, id, "max_duration")
	transport.slow.Store(false)
	require.Eventually(t, func() bool { return got.Load() >= sent }, 5*time.Second, 5*time.Millisecond, "what was sent")
	requireAlive(t, c)
	assert.NotContains(t, e.log.String(), stuckLine)
}

// down is the bytes session id sent its client.
func (e *sshEnv) down(id uuid.UUID) int64 { return e.p.active.countersOf(id).load()[1] }

// The grace counts from the end of the session, not from that of its target: a
// command that is over, its client in a pager, keeps its output and its status.
func TestPausedClientGetsOutput(t *testing.T) {
	e := floodSSH(t, Config{}, "flood")
	c, _ := e.deafClient(t)
	s, err := c.NewSession()
	require.NoError(t, err)
	out, err := s.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, s.Start("long"))
	time.Sleep(4 * stuckGraceTest)
	n, err := io.Copy(io.Discard, out)
	require.NoError(t, err)
	assert.EqualValues(t, longOutput, n)
	assert.Equal(t, 7, exitCode(t, s.Wait()))
	assert.NotContains(t, e.log.String(), stuckLine)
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
	require.Eventually(t, func() bool { return strings.Contains(e.log.String(), stuckLine) }, 2*time.Second, 5*time.Millisecond)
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
