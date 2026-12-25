package gateway

import (
	"context"
	"errors"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// clientText stands for what a client sent: no log line may hold it.
const clientText = "text-of-the-client-7c1d"

const panicsTotal = "werbot_gateway_panics_total "

// trap is a place in the gateway where the test puts in a panic once it is set.
type trap struct{ set atomic.Bool }

func (tr *trap) spring() {
	if tr.set.Swap(false) {
		panic(clientText)
	}
}

// trapConn is a connector whose sessions end with an error; trap is in what Run does after that.
type trapConn struct {
	funcConn
	trap *trap
}

func (c trapConn) Type() string {
	c.trap.spring()
	return c.funcConn.Type()
}

// trapSink is a recording with trap in its Close, the last part of a session's end.
type trapSink struct {
	nopSink
	trap *trap
}

func (s trapSink) Close(context.Context) error { s.trap.spring(); return nil }

// traps are the places of recoverEnv, by where they are.
type traps struct{ decide, record, run, end, request, forward trap }

// recoverEnv is an SSH front with a budget of its own over the resource "flood" of type typ,
// whose commands fail but for "wait", with traps.
func recoverEnv(t *testing.T, typ string) (*sshEnv, *traps, *windowBudget) {
	t.Helper()
	tr, policies := &traps{}, sshPolicies
	if typ == "ssh" {
		policies = sftpSSHPolicies
	}
	cfg := Config{MaxSessions: 10, Recording: func(uuid.UUID, int, int, string) RecordingSink {
		tr.record.spring()
		return trapSink{trap: &tr.end}
	}}
	withConnector(t, trapConn{trap: &tr.run, funcConn: funcConn{typ: typ, kinds: []Kind{KindTerminal, KindExec, KindStream},
		serve: func(ctx context.Context, s *Session) error {
			if s.Exec != nil && s.Exec.Command == "wait" {
				<-ctx.Done()
				return nil
			}
			if s.RemoteForward != nil {
				s.RemoteForward.Ready()
			}
			return errors.New("failed")
		}}})
	e := newSSHEnvWith(t, cfg, func(p *Pipeline) {
		p.now = func() time.Time { tr.decide.spring(); return time.Now() }
	})
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, policies, nil, res{"rflood", "flood", typ}))
	b := newTestBudget(1 << 40)
	f := e.front(cfg, e.host)
	f.stuckGrace, f.leftWait, f.window = stuckGraceTest, 6*stuckGraceTest, b
	srv := f.server(e.p)
	srv.SessionRequestCallback = func(ssh.Session, string) bool { tr.request.spring(); return true }
	forward := srv.RequestHandlers[tcpipForward]
	srv.RequestHandlers[tcpipForward] = func(ctx ssh.Context, s *ssh.Server, req *gossh.Request) (bool, []byte) {
		if tr.forward.set.Swap(false) {
			ctx.SetValue(forwardsKey{}, &forwards{}) // no map: a panic once the session is open
		}
		return forward(ctx, s, req)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	e.addr = e.serve(t, f, ln)
	return e, tr, b
}

// startShell starts a shell on c and reports the error of its end.
func startShell(t *testing.T, c *gossh.Client) error {
	t.Helper()
	s, err := c.NewSession()
	require.NoError(t, err)
	if err := s.Shell(); err != nil {
		return err
	}
	return s.Wait()
}

// A panic on a goroutine that the SSH library started, or in what the gateway does around a
// session, ends that connection: the client reads no exit status, everything the connection
// held is given back once, and the others go on.
func TestPanicEndsOneConnection(t *testing.T) {
	shell := func(t *testing.T, c *gossh.Client) { require.Error(t, startShell(t, c)) }
	stream := func(_ *testing.T, c *gossh.Client) {
		if nc, err := c.Dial("tcp", "10.0.0.5:5432"); err == nil {
			_, _ = nc.Read(make([]byte, 1))
		}
	}
	forward := func(_ *testing.T, c *gossh.Client) {
		_, _, _ = c.SendRequest(tcpipForward, true, gossh.Marshal(fwdMsg{"127.0.0.1", 8091}))
	}
	for name, tc := range map[string]struct {
		trap func(*traps) *trap
		do   func(t *testing.T, c *gossh.Client)
		ends []string // of the session that was started
	}{
		"shell, deciding":              {func(tr *traps) *trap { return &tr.decide }, shell, nil},
		"shell, recording":             {func(tr *traps) *trap { return &tr.record }, shell, []string{"error"}},
		"shell, after the connector":   {func(tr *traps) *trap { return &tr.run }, shell, []string{"error"}},
		"shell, closing":               {func(tr *traps) *trap { return &tr.end }, shell, []string{"error"}},
		"stream, deciding":             {func(tr *traps) *trap { return &tr.decide }, stream, nil},
		"stream, recording":            {func(tr *traps) *trap { return &tr.record }, stream, []string{"error"}},
		"stream, after the connector":  {func(tr *traps) *trap { return &tr.run }, stream, []string{"error"}},
		"sftp, deciding":               {func(tr *traps) *trap { return &tr.decide }, openKinds["sftp"], nil},
		"sftp, after the connector":    {func(tr *traps) *trap { return &tr.run }, openKinds["sftp"], []string{"error"}},
		"forward, deciding":            {func(tr *traps) *trap { return &tr.decide }, forward, nil},
		"forward, after the connector": {func(tr *traps) *trap { return &tr.run }, forward, []string{"error"}},
		"requests of a session": {func(tr *traps) *trap { return &tr.request }, func(t *testing.T, c *gossh.Client) {
			ch, reqs, err := c.OpenChannel("session", nil)
			require.NoError(t, err)
			go gossh.DiscardRequests(reqs)
			for range 100 { // more than x/crypto holds: somebody has to take them
				if _, err := ch.SendRequest("shell", false, nil); err != nil {
					return
				}
			}
		}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			typ := "flood"
			if strings.HasPrefix(name, "sftp") {
				typ = "ssh" // the only one with the subsystem
			}
			e, tr, b := recoverEnv(t, typ)
			other := e.client(t, "alice+flood")
			waits := e.opened(t, func() { startCommand(t, other, false, "wait") })
			before := runtime.NumGoroutine()

			c := e.client(t, "alice+flood")
			tc.trap(tr).set.Store(true)
			tc.do(t, c)
			over := make(chan struct{})
			go func() { _ = c.Wait(); close(over) }()
			select {
			case <-over:
			case <-time.After(5 * time.Second):
				t.Fatal("the connection is still open")
			}

			require.Eventually(t, func() bool { return e.p.active.used() == 1 }, 5*time.Second, 5*time.Millisecond, "the slot")
			require.Equal(t, []uuid.UUID{waits}, e.p.active.ids(), "the session of the other connection")
			require.Contains(t, scrape(t, e.reg), panicsTotal+"1\n")
			require.Eventually(t, func() bool { return b.tracked() == 1 }, 5*time.Second, 5*time.Millisecond, "the window budget counts only the other connection")
			for end := time.Now().Add(5 * time.Second); runtime.NumGoroutine() > before && time.Now().Before(end); { // Eventually has goroutines of its own
				time.Sleep(20 * time.Millisecond)
			}
			require.LessOrEqual(t, runtime.NumGoroutine(), before, "goroutines")
			require.Eventually(t, func() bool { return slices.Equal(tc.ends, e.reasons()) }, 5*time.Second, 5*time.Millisecond, "%v", e.reasons())
			require.Error(t, startShell(t, other), "the connector runs and fails")
			require.Contains(t, scrape(t, e.reg), panicsTotal+"1\n")

			log := e.log.String()
			require.Contains(t, log, "recover_test.go", "the place")
			require.Contains(t, log, "panic=string")
			require.NotContains(t, log, clientText)
			require.NotContains(t, log, "s3cret-value")
		})
	}
}

// reasons are the ends of sessions the server got.
func (e *sshEnv) reasons() (out []string) {
	e.f.with(func(f *fakeControl) {
		for _, end := range f.ends {
			out = append(out, end.reason)
		}
	})
	return out
}

// tracked is how many connections b counts.
func (b *windowBudget) tracked() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.conns)
}

// A login that panics is refused, at each of its steps, and the next one gets in.
func TestPanicRefusesLogin(t *testing.T) {
	for name, tc := range map[string]struct {
		at    int32 // the call of the clock that panics; 0: the check of the code does
		stack string
	}{"key": {1, ").auth("}, "verified key": {2, ").needsMFA("}, "second factor": {0, ").mfaChallenge."}} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			var fm *fakeMFA
			e := newSSHEnvWith(t, Config{}, func(p *Pipeline) {
				fm = withMFA(p)
				p.now = func() time.Time {
					if calls.Add(1) == tc.at {
						panic(clientText)
					}
					return time.Now()
				}
			})
			e.setMFARule(t, "rdb", "fake")
			fm.verify = func(code string) (bool, error) {
				if code == "000000" {
					panic(clientText)
				}
				return true, nil
			}
			_, err := e.dialMFA("alice+db", &kiClient{answers: []string{"000000"}}, &syncBuffer{})
			require.Error(t, err)
			require.Contains(t, scrape(t, e.reg), panicsTotal+"1\n")
			require.Contains(t, e.log.String(), tc.stack)
			require.NotContains(t, e.log.String(), clientText)

			c, err := e.dialMFA("alice+db", &kiClient{answers: []string{"123456"}}, &syncBuffer{})
			require.NoError(t, err)
			require.NoError(t, c.Close())
		})
	}
}

// The relay of a session's requests ends its channel and connection when it panics, and takes
// what is left of them: the library waits for that before it sees the end.
func TestPanicOfRequestRelay(t *testing.T) {
	e := newSSHEnv(t, Config{})
	conn := &fakeCloser{}
	ctx := &fakeConnContext{ctx: t.Context()}
	ctx.SetValue(connWindowKey{}, &connWindow{conn: conn, h: &sshHandler{p: e.p, log: e.p.log}})
	cctx := newChannelContext(ctx)
	in := make(chan *gossh.Request, 1)
	_, out, err := earlyWindowFilter{fakeNewChannel{in: in}, cctx}.Accept()
	require.NoError(t, err)
	in <- nil // no request at all
	_, open := <-out
	require.False(t, open, "gliderlabs reads the end of the requests")
	<-cctx.Done()
	require.Eventually(t, func() bool { return conn.closed.Load() }, 5*time.Second, time.Millisecond)
	for range 100 {
		select {
		case in <- &gossh.Request{Type: "env"}:
		case <-time.After(5 * time.Second):
			t.Fatal("nobody takes the requests")
		}
	}
	require.Contains(t, scrape(t, e.reg), panicsTotal+"1\n")
}
