package gateway

import (
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// timedRun is how long a session on "srv" runs, timedLag how long one that
// was cut takes to end.
const timedRun, timedLag = time.Second, 4 * time.Second

// timed runs for timedRun and exits 0 without output.
func timed(ctx context.Context, s *Session) error {
	select {
	case <-time.After(timedRun):
	case <-ctx.Done():
		time.Sleep(timedLag)
		return ctx.Err()
	}
	if s.Exec != nil {
		s.Exec.SetExitStatus(0)
	}
	return nil
}

// newTimedEnv is a pipeline env whose resource "srv" (ssh) is timed.
func newTimedEnv(t *testing.T) *pipeEnv {
	t.Helper()
	return newSSHServeEnv(t, timed)
}

// newSSHServeEnv is a pipeline env whose resource "srv" (ssh) runs serve.
func newSSHServeEnv(t *testing.T, serve func(context.Context, *Session) error) *pipeEnv {
	t.Helper()
	withSSHConnector(t, serve)
	e := newPipeEnv(t, 10)
	e.m["rsrv"] = uuid.New()
	e.f.setPolicy(sftpPolicy(t, e.m, "v1", sftpSSHPolicies))
	return e
}

// drains drains p with timeout and returns how long that took.
func drains(p *Pipeline, timeout time.Duration) time.Duration {
	start := time.Now()
	p.drain(timeout)
	return time.Since(start)
}

// The last session of a drain ends the drain only after its client was sent the
// outcome: here every write to the client takes a while.
func TestDrainWaitsForExitStatus(t *testing.T) {
	const slow = 100 * time.Millisecond
	ssh := func(start func(*testing.T, *gossh.Client) (outcome func() (int, bool))) func(*testing.T) {
		return func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRelayEnv(t, newTimedEnv(t))
				st := r.relay(t, relayIP)
				outcome := start(t, r.login(t, st, "alice+srv"))
				synctest.Wait()
				require.Len(t, r.p.active.ids(), 1, "the command runs")
				st.slow.Store(int64(slow))
				took := drains(r.p, time.Minute)
				code, ok := outcome()
				assert.True(t, ok, "the client got an exit status")
				assert.Zero(t, code)
				assert.GreaterOrEqual(t, took, timedRun+slow)
				assert.Less(t, took, timedRun+r.p.flushTimeout, "the drain ends with the write")
			})
		}
	}
	web := func(wt WebTicket, check func(*testing.T, *fakeStream)) func(*testing.T) {
		return func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := serveWeb(t, newTimedEnv(t))
				wt.Resource, wt.ClientIP = "srv", browserIP
				st := w.open(t, wt)
				synctest.Wait()
				require.Len(t, w.p.active.ids(), 1, "the session runs")
				st.slow.Store(int64(slow))
				took := drains(w.p, time.Minute)
				select {
				case <-st.closed:
				default:
					t.Fatal("the drain ended before the stream was closed")
				}
				assert.Equal(t, "closed", st.closedWith(t))
				assert.Less(t, took, timedRun+w.p.flushTimeout, "the drain ends with the write")
				if check != nil {
					check(t, st)
				}
			})
		}
	}
	command := func(pty bool) func(*testing.T, *gossh.Client) func() (int, bool) {
		return func(t *testing.T, c *gossh.Client) func() (int, bool) {
			s, err := c.NewSession()
			require.NoError(t, err)
			if pty {
				require.NoError(t, s.RequestPty("xterm", 40, 120, gossh.TerminalModes{}))
			}
			require.NoError(t, s.Start("uname"))
			return func() (int, bool) { return 0, assert.NoError(t, s.Wait()) }
		}
	}
	t.Run("ssh exec", ssh(command(false)))
	t.Run("ssh terminal", ssh(command(true)))
	t.Run("sftp", ssh(func(t *testing.T, c *gossh.Client) func() (int, bool) {
		status := make(chan int, 1)
		go func() {
			_, _, code := sftpSubsystem(t, c)
			status <- code
		}()
		return func() (int, bool) { code := <-status; return code, code >= 0 }
	}))
	t.Run("web exec", web(WebTicket{Mode: "exec", Kind: KindExec, Command: "uname"}, func(t *testing.T, st *fakeStream) {
		assert.Equal(t, execOut{codes: []int32{0}}, readExecFrames(t, []byte(st.output())))
	}))
	t.Run("web terminal", web(WebTicket{Mode: "web", Kind: KindTerminal, Window: Window{120, 40}}, nil))
}

// slowListener delays every write of its connections by delay.
type slowListener struct {
	net.Listener
	delay atomic.Int64 // a time.Duration
}

type slowConn struct {
	net.Conn
	l *slowListener
}

func (l *slowListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return slowConn{c, l}, nil
}

func (c slowConn) Write(p []byte) (int, error) {
	time.Sleep(time.Duration(c.l.delay.Load()))
	return c.Conn.Write(p)
}

// The last terminal of a drain reads why it was closed before its connection closes,
// here over TCP to a client that gets every write late.
func TestDrainWaitsForCloseText(t *testing.T) {
	e := newSSHEnv(t, Config{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	slow := &slowListener{Listener: ln}
	e.addr = e.serve(t, e.front(Config{}, e.host), slow)
	s, err := e.client(t, "alice+blocker").NewSession()
	require.NoError(t, err)
	require.NoError(t, s.RequestPty("xterm", 40, 120, gossh.TerminalModes{}))
	out, err := s.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, s.Shell())
	require.Eventually(t, func() bool { return len(e.p.active.ids()) == 1 }, 5*time.Second, time.Millisecond)
	id := e.p.active.ids()[0]

	slow.delay.Store(int64(20 * time.Millisecond))
	drained := make(chan struct{})
	go func() { defer close(drained); e.p.drain(time.Minute) }()
	require.Eventually(t, func() bool { _, reason := e.p.ready(); return reason == "draining" }, 5*time.Second, time.Millisecond)
	e.p.active.Terminate(id, "terminated")
	text, err := io.ReadAll(out)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(text), "Session closed: terminated\r\n"), "the client reads %q", text)
	<-drained
}

// A client that takes no more data holds a drain for flushTimeout at most, and
// what a cancelled session took to end counts toward it.
func TestDrainBoundsStalledClient(t *testing.T) {
	for name, tc := range map[string]struct{ timeout, want time.Duration }{
		"command ended": {time.Minute, timedRun + 10*time.Second},
		"session cut":   {0, 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRelayEnv(t, newTimedEnv(t))
				st := r.relay(t, relayIP)
				s, err := r.login(t, st, "alice+srv").NewSession()
				require.NoError(t, err)
				require.NoError(t, s.Start("uname"))
				synctest.Wait()
				require.Len(t, r.p.active.ids(), 1)
				st.slow.Store(int64(time.Hour))
				assert.Equal(t, tc.want, drains(r.p, tc.timeout))
				assert.Contains(t, r.log.String(), "drain: a client did not take the end of its session in time")
			})
		})
	}
}

// A user in the resource menu runs nothing: the drain does not wait for a choice.
func TestDrainIgnoresMenu(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRelayEnv(t, newTimedEnv(t))
		s, err := r.login(t, r.relay(t, relayIP), "alice").NewSession()
		require.NoError(t, err)
		require.NoError(t, s.RequestPty("xterm", 40, 120, gossh.TerminalModes{}))
		in, err := s.StdinPipe()
		require.NoError(t, err)
		defer in.Close() //nolint:errcheck // test
		require.NoError(t, s.Shell())
		synctest.Wait()
		assert.Zero(t, drains(r.p, time.Minute))
	})
}
