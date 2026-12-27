package gateway

import (
	"context"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// stuckClient is the client side of a stream that takes nothing on stderr until it closes.
type stuckClient struct {
	net.Conn
	asked chan struct{} // closed with the first text
	gone  chan struct{}
}

type stuckText struct{ c *stuckClient }

func (stuckText) Read([]byte) (int, error) { return 0, io.EOF }
func (w stuckText) Write([]byte) (int, error) {
	close(w.c.asked)
	<-w.c.gone
	return 0, io.EOF
}

func (c *stuckClient) Stderr() io.ReadWriter { return stuckText{c} }
func (c *stuckClient) Close() error {
	defer func() { _ = recover() }() // closed before
	close(c.gone)
	return c.Conn.Close()
}

// runStuck runs a stream session whose client is stuck.
func runStuck(t *testing.T, e *pipeEnv) (*Session, *stuckClient) {
	t.Helper()
	s, err := e.p.Open(t.Context(), e.target(KindStream, "10.0.0.5:5432"))
	require.NoError(t, err)
	near, far := net.Pipe()
	client := &stuckClient{Conn: near, asked: make(chan struct{}), gone: make(chan struct{})}
	s.Stream = client
	done := make(chan struct{})
	ctx := context.WithValue(t.Context(), ssh.ContextKeyClientVersion, ourClient)
	go func() { defer close(done); _ = e.p.Run(ctx, s, funcConn{typ: "plainstream", serve: echo}) }()
	t.Cleanup(func() { <-done; _ = far.Close() })
	synctest.Wait()
	return s, client
}

// A client that does not take the text holds up the end of its own session for a second
// and that of no other one.
func TestCutSessionStalledClient(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPlainEnv(t)
		stalled, client := runStuck(t, e)
		other := e.open(t, "blocker", KindExec)
		e.runBlocker(t, other)
		synctest.Wait()

		start := time.Now()
		e.f.lose()
		e.f.hold()
		e.p.checkStale(start.Add(2 * StaleAfter))
		require.Zero(t, time.Since(start), "the check goes on")
		<-client.asked
		require.Equal(t, []string{"policy_stale"}, e.endedWith(other.ID))
		time.Sleep(farewellLimit - time.Millisecond)
		require.Empty(t, e.endedWith(stalled.ID))
		time.Sleep(time.Millisecond)
		require.Equal(t, []string{"policy_stale"}, e.endedWith(stalled.ID))
	})
}

// A cut that takes the access ends a session at once, also while its text waits.
func TestCutSessionRevokedMeanwhile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPlainEnv(t)
		s, client := runStuck(t, e)
		e.p.active.TerminateAll(ErrStaleHeld)
		<-client.asked
		e.p.active.Terminate(s.ID, "terminated")
		require.Equal(t, []string{"terminated"}, e.endedWith(s.ID))
	})
}

// The text comes whole between two lines of a command that writes to stderr meanwhile.
func TestCutSessionWritingStderr(t *testing.T) {
	lines := []string{strings.Repeat("a", 3000) + "\n", "b\n", strings.Repeat("c", 500) + "\n"}
	withSSHConnector(t, func(ctx context.Context, s *Session) error {
		for i := 0; ctx.Err() == nil; i++ {
			_, _ = io.WriteString(s.Exec.Stderr, lines[i%len(lines)])
		}
		return nil
	})
	e := newSSHEnv(t, Config{})
	e.m["rsrv"] = uuid.New()
	e.f.setPolicy(sftpPolicy(t, e.m, "v2", sftpSSHPolicies))
	o := openCut(t, e.client(t, "alice+srv"), "session", nil, &gossh.Request{Type: "exec", Payload: gossh.Marshal(struct{ V string }{"make"})})
	time.AfterFunc(100*time.Millisecond, func() { e.p.active.TerminateAll(ErrStaleHeld) })
	_, errOut, _ := o.read(t)
	require.Equal(t, 1, strings.Count(errOut, cutLine))
	for line := range strings.Lines(strings.Replace(errOut, cutLine, "", 1)) {
		require.Contains(t, lines, line)
	}
}

// SFTP says on the same stderr that its target failed. With both texts waiting for the
// client, each one still comes whole.
func TestCutSessionFailingMeanwhile(t *testing.T) {
	warning := strings.Repeat("w", 200) + "\n" // leaves the channel a packet buffer
	full, fail := make(chan struct{}), make(chan struct{})
	withSSHConnector(t, func(_ context.Context, s *Session) error {
		_, _ = io.WriteString(s.Exec.Stderr, warning)
		_, _ = s.Exec.Stdout.Write(make([]byte, 2<<20-len(warning))) // with it the whole window of the client
		close(full)
		<-fail
		return io.ErrUnexpectedEOF
	})
	e := newSSHEnv(t, Config{})
	e.m["rsrv"] = uuid.New()
	e.f.setPolicy(sftpPolicy(t, e.m, "v2", sftpSSHPolicies))
	o := openCut(t, e.client(t, "alice+srv"), "session", nil, &gossh.Request{Type: "subsystem", Payload: gossh.Marshal(struct{ V string }{"sftp"})})
	<-full
	e.p.active.TerminateAll(ErrStaleHeld)
	close(fail)
	time.Sleep(100 * time.Millisecond) // both wait
	_, errOut, _ := o.read(t)
	require.ElementsMatch(t, []string{warning, cutLine, "Connection to srv failed\r\n"}, slices.Collect(strings.Lines(errOut)))
}
