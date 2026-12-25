package gateway

import (
	"context"
	"io"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// leftSSH is floodSSH whose remote forwards get as many connections at the target as
// their port says past 9000; no client answers for one.
func leftSSH(t *testing.T, cfg Config) *sshEnv {
	t.Helper()
	withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec, KindStream}, serve: func(ctx context.Context, s *Session) error {
		if s.RemoteForward == nil {
			return flood(ctx, s)
		}
		s.RemoteForward.Ready()
		g := NewGuard(func() {}, s.Secret)
		for range s.RemoteForward.BindPort - 9000 {
			g.Go(func() error { _, err := s.RemoteForward.Open("127.0.0.1", 40000); return err })
		}
		return g.Wait()
	}})
	return serveFlood(t, cfg, "flood", sshPolicies, stuckGraceTest)
}

// leftClient is a client of alice that leaves calls behind.
func (e *sshEnv) leftClient(t *testing.T) *gossh.Client {
	t.Helper()
	c, _ := e.deafClient(t)
	return e.leaving(t, c)
}

// leaving is c with one session that goes on; it answers for no connection of a
// forward.
func (e *sshEnv) leaving(t *testing.T, c *gossh.Client) *gossh.Client {
	t.Helper()
	e.opened(t, func() { startCommand(t, c, false, "wait") })
	unanswered(c)
	return c
}

// unanswered has c answer for no connection of a forward.
func unanswered(c *gossh.Client) {
	opens := c.HandleChannelOpen("forwarded-tcpip")
	go func() {
		for range opens { // unanswered
		}
	}()
}

// leave has c leave n calls behind: it cancels a forward that waits for n answers.
func (e *sshEnv) leave(t *testing.T, c *gossh.Client, n uint32) {
	t.Helper()
	before := e.p.active.used()
	require.True(t, sendForward(t, c, tcpipForward, "localhost", 9000+n))
	_, _, _ = c.SendRequest(cancelTCPIPForward, true, gossh.Marshal(fwdMsg{"localhost", 9000 + n})) // past a bound the connection is gone
	require.Eventually(t, func() bool { return e.p.active.used() <= before }, 10*time.Second, 5*time.Millisecond, "the slot is taken")
}

func requireGone(t *testing.T, c *gossh.Client) {
	t.Helper()
	gone := make(chan struct{})
	go func() { defer close(gone); _ = c.Wait() }()
	require.True(t, waitFor(gone, 5*time.Second), "the connection is open")
}

// Sessions whose calls are left behind one after the other hold no slot, and past
// the bound of their connection it closes. Nothing stays behind.
func TestLeftCallsOfConnection(t *testing.T) {
	e := leftSSH(t, Config{MaxSessions: 3})
	other := e.leftClient(t)
	before := runtime.NumGoroutine()
	c := e.leftClient(t)
	for range maxLeftConn / 4 {
		e.leave(t, c, 4)
		requireAlive(t, c)
	}
	require.Equal(t, 2, e.p.active.used())
	assert.NotContains(t, e.log.String(), stuckLine)
	e.leave(t, c, 1)
	requireGone(t, c)
	requireAlive(t, other)
	assert.Equal(t, 1, strings.Count(e.log.String(), stuckLine), "%s", e.log.String())
	assert.Contains(t, e.log.String(), "too many calls wait for the client")
	require.Eventually(t, func() bool { return runtime.NumGoroutine() <= before+2 }, 5*time.Second, 20*time.Millisecond, "goroutines left behind")
}

// The bound of a person holds over all connections; another person has one of their
// own.
func TestLeftCallsOfPerson(t *testing.T) {
	e := leftSSH(t, Config{MaxSessions: 20})
	var full []*gossh.Client
	for range maxLeftPerson / maxLeftConn {
		c := e.leftClient(t)
		e.leave(t, c, maxLeftConn)
		full = append(full, c)
	}
	last := e.leftClient(t)
	e.leave(t, last, 1)
	requireGone(t, last)
	assert.Contains(t, e.log.String(), "too many calls of the person")
	for _, c := range full {
		requireAlive(t, c)
	}
	bob, err := e.dial("bob+flood", e.keys["bob"])
	require.NoError(t, err)
	defer bob.Close() //nolint:errcheck // test client
	e.leave(t, e.leaving(t, bob), maxLeftConn)
	requireAlive(t, bob)
	require.NoError(t, full[0].Close())
	again := e.leftClient(t)
	require.Eventually(t, func() bool { return e.p.active.used() == len(full)+1 }, 5*time.Second, 5*time.Millisecond)
	e.leave(t, again, 1)
	requireAlive(t, again)
}

// A connection with a call left behind waits for it from the end of its last session
// on, and then closes.
func TestLeftCallsOfLastSession(t *testing.T) {
	e := leftSSH(t, Config{})
	c, _ := e.deafClient(t)
	s, err := c.NewSession()
	require.NoError(t, err)
	id := e.opened(t, func() { require.NoError(t, s.Start("wait")) })
	unanswered(c)
	e.leave(t, c, 1)
	requireAlive(t, c)
	e.p.active.Terminate(id, "terminated")
	requireGone(t, c)
	assert.Contains(t, e.log.String(), limitReason)
}

// A session that ends by itself, the last one of a connection with a call that an
// older one left behind, gets its output and its exit status out.
func TestLeftCallsKeepExitStatus(t *testing.T) {
	e := leftSSH(t, Config{})
	c, _ := e.deafClient(t)
	s, err := c.NewSession()
	require.NoError(t, err)
	out, err := s.StdoutPipe()
	require.NoError(t, err)
	e.opened(t, func() { require.NoError(t, s.Start("long")) })
	unanswered(c)
	e.leave(t, c, 1)
	n, err := io.Copy(io.Discard, out)
	require.NoError(t, err)
	assert.EqualValues(t, longOutput, n)
	assert.Equal(t, 7, exitCode(t, s.Wait()))
	assert.NotContains(t, e.log.String(), stuckLine)
	requireGone(t, c) // the wait for the older one is over
}

// A connection of a forward that the client confirms after the forward is over
// closes: nobody is there to use it.
func TestLateForwardAnswer(t *testing.T) {
	e := leftSSH(t, Config{})
	c, _ := e.deafClient(t)
	e.opened(t, func() { startCommand(t, c, false, "wait") })
	chans := c.HandleChannelOpen("forwarded-tcpip")
	e.leave(t, c, 1)
	ch, reqs, err := (<-chans).Accept()
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs)
	over := make(chan error, 1)
	go func() { _, err := ch.Read(make([]byte, 1)); over <- err }()
	select {
	case err := <-over:
		require.ErrorIs(t, err, io.EOF)
	case <-time.After(5 * time.Second):
		t.Fatal("the channel is open")
	}
	requireAlive(t, c)
}

// A pager keeps its wait when an administrator terminates another session of its connection
// and the client answers for that one.
func TestPagerOutlivesTerminatedNeighbour(t *testing.T) {
	e := leftSSH(t, Config{MaxSessions: 5})
	c, _ := e.deafClient(t)
	other := e.opened(t, func() { startCommand(t, c, false, "wait") })
	unanswered(c)
	e.leave(t, c, 1)
	gone := make(chan struct{})
	go func() { defer close(gone); _ = c.Wait() }()
	start := time.Now()
	e.p.active.Terminate(other, "terminated")
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Fatal("the wait has no end")
	}
	assert.Greater(t, time.Since(start), 5*stuckGraceTest, "the wait for a pager is 6 graces")
}
