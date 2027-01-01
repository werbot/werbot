package gateway

import (
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/durationpb"
)

// supportFor makes every session that starts from now on one of a support access with
// left to go; 0: of a regular member.
func (e *pipeEnv) supportFor(left time.Duration) {
	e.f.with(func(f *fakeControl) { f.accessLeft = left })
}

// TestSupportSessionEndsWithoutTunnel: the gateway ends a session of support when the
// time that the server gave has passed, without a tunnel and also after a new snapshot
// and a reconnect; the session of a regular member goes on.
func TestSupportSessionEndsWithoutTunnel(t *testing.T) {
	for _, back := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			e := newPipeEnv(t, 10)
			startSweeper(t, e.p)
			member := e.open(t, "blocker", KindTerminal)
			e.runTerminal(t, member)
			e.supportFor(40 * time.Minute)
			s := e.open(t, "blocker", KindTerminal)
			client, done := e.runTerminal(t, s)

			lost := time.Now()
			e.f.with(func(f *fakeControl) { f.connected, f.downSince = false, lost })
			time.Sleep(20 * time.Minute)
			if back {
				e.f.with(func(f *fakeControl) { f.connected, f.downSince = true, time.Time{} })
				e.f.setPolicy(compileV(t, e.m, "v2", pipePolicies, res{"rblocker", "blocker", "blocker"}))
			}
			time.Sleep(20*time.Minute - time.Millisecond)
			require.Empty(t, e.endedWith(s.ID), "not before the end of the access")
			time.Sleep(time.Millisecond)
			readText(t, client, "Session closed: support access ended\r\n")
			<-done
			require.Equal(t, []string{"support_access"}, e.endedWith(s.ID))
			require.Equal(t, -1, exitStatus(s, 0), "cut by the gateway")

			time.Sleep(time.Hour)
			require.Empty(t, e.endedWith(member.ID))
		})
	}
}

// TestSupportSessionSmallerLimit: the first of the limits ends a session of support:
// its access, the maximum duration or the idle timeout of the resource.
func TestSupportSessionSmallerLimit(t *testing.T) {
	for _, c := range []struct {
		name            string
		left, max, idle time.Duration
		at              time.Duration
		reason          string
	}{
		{"access before the maximum", 10 * time.Minute, time.Hour, 0, 10 * time.Minute, "support_access"},
		{"maximum before the access", time.Hour, 10 * time.Minute, 0, 10 * time.Minute, "max_duration"},
		{"idle before the access", time.Hour, 2 * time.Hour, 5 * time.Minute, 5 * time.Minute, "idle_timeout"},
		{"no other limit", time.Hour, 0, 0, time.Hour, "support_access"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newPipeEnv(t, 10)
				e.p.cfg.MaxDuration, e.p.cfg.IdleTimeout = c.max, c.idle
				startSweeper(t, e.p)
				e.supportFor(c.left)
				s := e.open(t, "blocker", KindExec)
				s.Exec = &Exec{Stderr: io.Discard}
				e.runBlocker(t, s)
				time.Sleep(c.at - time.Millisecond)
				require.Empty(t, e.endedWith(s.ID))
				time.Sleep(sweepEvery + time.Millisecond)
				require.Equal(t, []string{c.reason}, e.endedWith(s.ID))
			})
		})
	}
}

// TestSupportSessionEndsBeforeRun: an access that ends while the session is being
// opened ends it when it runs, unless a terminate came first; one whose session ended
// earlier leaves nothing behind.
func TestSupportSessionEndsBeforeRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t, 10)
		e.supportFor(time.Minute)
		late, early := e.open(t, "blocker", KindTerminal), e.open(t, "blocker", KindTerminal)
		stopped := e.open(t, "blocker", KindTerminal)
		e.p.abort(early)
		e.p.active.Terminate(stopped.ID, "terminated")
		time.Sleep(2 * time.Minute)
		client, done := e.runTerminal(t, late)
		readText(t, client, "Session closed: support access ended\r\n")
		<-done
		require.Equal(t, []string{"support_access"}, e.endedWith(late.ID))
		require.Equal(t, []string{"error"}, e.endedWith(early.ID))
		client, done = e.runTerminal(t, stopped)
		readText(t, client, "Session closed: terminated\r\n")
		<-done
		require.Equal(t, []string{"terminated"}, e.endedWith(stopped.ID))
		require.Empty(t, e.p.active.early, "the timer of an ended session is stopped")
	})
}

// TestSupportSessionEndsEachKind: the end of the access reaches a session of every
// front and kind over SSH, and closes only that session: the shell reads why, a command
// and a forwarded port close, as for each other end by the gateway.
func TestSupportSessionEndsEachKind(t *testing.T) {
	e := newSSHEnv(t, Config{})
	const left = 300 * time.Millisecond
	e.f.with(func(f *fakeControl) { f.accessLeft = left })
	c := e.client(t, "alice+blocker")

	for _, command := range []string{"", "sleep 60"} {
		s, err := c.NewSession()
		require.NoError(t, err)
		var out, errOut syncBuffer
		s.Stdout, s.Stderr = &out, &errOut
		if command == "" {
			require.NoError(t, s.RequestPty("xterm", 40, 80, nil))
			require.NoError(t, s.Shell())
		} else {
			require.NoError(t, s.Start(command))
		}
		start := time.Now()
		ended := make(chan error, 1)
		go func() { ended <- s.Wait() }()
		select {
		case <-ended:
		case <-time.After(10 * time.Second):
			t.Fatalf("%q is still open", command)
		}
		assert.GreaterOrEqual(t, time.Since(start), left/2, "%q ran until the end of the access", command)
		if command == "" {
			assert.Contains(t, out.String(), "Session closed: support access ended")
		} else {
			assert.NotContains(t, out.String()+errOut.String(), "Session closed")
		}
	}

	conn, err := c.Dial("tcp", "127.0.0.1:80")
	require.NoError(t, err)
	readEnd(t, conn)
	require.Eventually(t, func() bool { return len(e.endReasons()) == 3 }, 10*time.Second, 10*time.Millisecond)
	assert.Equal(t, []string{"support_access", "support_access", "support_access"}, e.endReasons())

	_, _, err = c.SendRequest("keepalive@openssh.com", true, nil)
	assert.NoError(t, err, "the connection itself stays")
}

// TestSessionEndsWithoutReader: a terminal that nobody reads does not hold the end of its
// session: the end is reported, the recording closed and the slot free at once. The text
// is still there for a client that reads later.
func TestSessionEndsWithoutReader(t *testing.T) {
	for reason, text := range map[string]string{"support_access": "support access ended", "terminated": "terminated"} {
		synctest.Test(t, func(t *testing.T) {
			e := newPipeEnv(t, 1)
			e.supportFor(time.Minute)
			s := e.open(t, "blocker", KindTerminal)
			client, done := e.runTerminal(t, s)
			if reason == "terminated" {
				synctest.Wait()
				e.p.active.Terminate(s.ID, reason)
			} else {
				time.Sleep(time.Minute)
			}
			require.Equal(t, []string{reason}, e.endedWith(s.ID))
			require.False(t, e.inHeartbeat(s.ID))
			require.Zero(t, e.p.active.used())
			readText(t, client, "Session closed: "+text+"\r\n")
			<-done
		})
	}
}

// TestSupportAgentSessionEnds: the session of an agent of support ends with the access too.
func TestSupportAgentSessionEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newActiveSessions(nil, nil)
		id := uuid.New()
		a.add(id, &tracked{req: AccessRequest{User: User{Agent: &Agent{ID: uuid.New()}}}, started: time.Now(), accessEnds: time.Now().Add(time.Minute)})
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		a.bind(ctx, id, cancel)
		time.Sleep(time.Minute)
		synctest.Wait()
		require.Equal(t, causeSupport, context.Cause(ctx))
	})
}

// readEnd reads conn until the other side closes it.
func readEnd(t *testing.T, conn net.Conn) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		b := make([]byte, 64)
		for {
			if _, err := conn.Read(b); err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the connection is still open")
	}
}

// TestStartSessionWithoutAccessLeft: an answer without the field, that of a regular
// member and of an older server, sets no end; one with it, also without any time left, is
// a time from the call on by the clock of the gateway, whatever that shows.
func TestStartSessionWithoutAccessLeft(t *testing.T) {
	e := newTunnelEnv(t, nil, time.Hour)
	start := func() started {
		t.Helper()
		st, err := e.c.StartSession(t.Context(), testUserID, uuid.New(), netip.MustParseAddr("192.0.2.7"), KindTerminal, "", "", nil, nil, startArgs{})
		require.NoError(t, err)
		return st
	}
	assert.True(t, start().AccessEnds.IsZero())

	for _, left := range []time.Duration{time.Hour, time.Millisecond, 0, -time.Hour} {
		e.f.with(func(f *fakeTunnel) { f.accessLeft = durationpb.New(left) })
		before := time.Now()
		ends := start().AccessEnds
		assert.GreaterOrEqual(t, ends.Sub(before), left)
		e.f.with(func(f *fakeTunnel) {
			assert.LessOrEqual(t, ends.Sub(f.startedAt), left, "from before the call: the way of the answer moves nothing back")
		})
		assert.Contains(t, ends.String(), " m=", "counted by the monotonic clock, so a changed wall clock does not move it")
	}
}
