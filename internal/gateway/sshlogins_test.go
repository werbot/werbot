package gateway

import (
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// draws is a source of chance that gives v every time.
func draws(v float64) func() float64 { return func() float64 { return v } }

func TestLoginLimitChance(t *testing.T) {
	const almostOne = 1 - 1e-9
	for _, tc := range []struct {
		open  int64
		drawn float64
		in    bool
	}{
		{0, 0, true},
		{loginsFree - 1, 0, true},
		{loginsFree, 0, true},
		{loginsFree + 1, 0, false},
		{loginsFree + 1, 0.002, true},
		{640, 0.499, false}, // half of the way
		{640, 0.5, true},
		{loginsMax - 1, 0.998, false},
		{loginsMax - 1, almostOne, true},
		{loginsMax, almostOne, false},
		{2 * loginsMax, almostOne, false},
	} {
		l := newLoginLimit(nil, slog.New(slog.DiscardHandler))
		l.chance = draws(tc.drawn)
		l.open.Store(tc.open)
		over := l.take()
		require.Equal(t, tc.in, over != nil, "%d open, drawn %v", tc.open, tc.drawn)
		if over != nil {
			require.Equal(t, tc.open+1, l.open.Load())
			over()
			over()
		}
		require.Equal(t, tc.open, l.open.Load(), "given back once; a refused connection holds no place")
	}
}

// The limit holds when connections come at the same time.
func TestLoginLimitFull(t *testing.T) {
	l := newLoginLimit(nil, slog.New(slog.DiscardHandler))
	l.chance = func() float64 { runtime.Gosched(); return 1 - 1e-9 } // refused only at loginsMax; the others come in between
	overs := make(chan func(), 2*loginsMax)
	var wg sync.WaitGroup
	for range 2 * loginsMax {
		wg.Go(func() {
			if over := l.take(); over != nil {
				overs <- over
			}
		})
	}
	wg.Wait()
	require.LessOrEqual(t, len(overs), loginsMax)
	require.EqualValues(t, len(overs), l.open.Load())
	for l.open.Load() < loginsMax {
		require.NotNil(t, l.take())
	}
	(<-overs)()
	require.NotNil(t, l.take(), "a place given back is free")
	require.Nil(t, l.take())
}

func TestLoginLimitMetricAndLog(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg, log := metrics.NewRegistry(), &syncBuffer{}
		l := newLoginLimit(reg, slog.New(slog.NewTextHandler(log, nil)))
		lines := func() int { return strings.Count(log.String(), "too many sign-ins are not finished") }
		require.NotNil(t, l.take())
		require.Zero(t, lines())
		l.open.Store(loginsMax)
		for range 3 {
			require.Nil(t, l.take())
		}
		require.Equal(t, 1, lines())
		time.Sleep(windowLogEvery - time.Millisecond)
		require.Nil(t, l.take())
		require.Equal(t, 1, lines(), "one line in 10 s")
		time.Sleep(time.Millisecond)
		require.Nil(t, l.take())
		require.Equal(t, 2, lines())
		require.Contains(t, scrape(t, reg), "werbot_gateway_ssh_logins_refused_total 5\n")
	})
}

// A connection holds its place until its sign-in ends, however it ends.
func TestLoginPlaceGivenBack(t *testing.T) {
	signIn := func(r *relayEnv, s *sshStream) error {
		conn := relayClient{Conn: newRelayConn(clientEnd{s}, netip.IPv4Unspecified()), s: s}
		_, _, _, err := gossh.NewClientConn(conn, "relay", &gossh.ClientConfig{User: "alice+fake",
			Auth: []gossh.AuthMethod{gossh.PublicKeys(r.key)}, HostKeyCallback: gossh.FixedHostKey(r.host.PublicKey())})
		return err
	}
	for name, tc := range map[string]struct {
		onAuth  func()
		authErr error
		end     func(t *testing.T, r *relayEnv, s *sshStream) (open bool)
	}{
		"signed in": {end: func(t *testing.T, r *relayEnv, s *sshStream) bool {
			r.login(t, s, "alice+fake")
			return true
		}},
		"signed in, control plane away": {authErr: connect.NewError(connect.CodeUnavailable, nil), end: func(t *testing.T, r *relayEnv, s *sshStream) bool {
			r.login(t, s, "alice+fake")
			return true
		}},
		"key refused": {authErr: connect.NewError(connect.CodeNotFound, nil), end: func(t *testing.T, r *relayEnv, s *sshStream) bool {
			require.Error(t, signIn(r, s))
			return false
		}},
		"panic": {onAuth: func() { panic("boom") }, end: func(t *testing.T, r *relayEnv, s *sshStream) bool {
			require.Error(t, signIn(r, s))
			return false
		}},
		"client leaves": {end: func(_ *testing.T, _ *relayEnv, s *sshStream) bool {
			s.in <- browserClosed
			return false
		}},
		"time-out": {end: func(t *testing.T, r *relayEnv, _ *sshStream) bool {
			time.Sleep(relayHandshakeTimeout - time.Millisecond)
			synctest.Wait()
			assert.EqualValues(t, 1, r.front.logins.open.Load(), "held until the limit of the handshake")
			time.Sleep(time.Millisecond)
			return false
		}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newRelayEnv(t, newPipeEnv(t, 10))
				inAuth := int64(-1)
				r.f.with(func(f *fakeControl) {
					f.authErr = tc.authErr
					f.onAuth = func() {
						inAuth = r.front.logins.open.Load()
						if tc.onAuth != nil {
							tc.onAuth()
						}
					}
				})
				s := r.relay(t, relayIP)
				synctest.Wait()
				require.EqualValues(t, 1, r.front.logins.open.Load(), "counted from the accept")
				open := tc.end(t, r, s)
				synctest.Wait()
				assert.Zero(t, r.front.logins.open.Load())
				assert.Equal(t, open, !s.isClosed())
				r.f.with(func(f *fakeControl) {
					if len(f.authCalls) > 0 {
						assert.EqualValues(t, 1, inAuth, "held while the key is checked")
					}
				})
			})
		})
	}
}

// The second factor belongs to the sign-in: its place is held until the answer.
func TestLoginPlaceHeldForSecondFactor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, fm := mfaPipe(t, "any")
		fm.verify = func(code string) (bool, error) { return code == "123456", nil }
		r := newRelayEnv(t, e)
		asked := int64(-1)
		answer := func(_, _ string, questions []string, _ []bool) ([]string, error) {
			if len(questions) == 0 {
				return nil, nil
			}
			asked = r.front.logins.open.Load()
			return []string{"123456"}, nil
		}
		r.login(t, r.relay(t, relayIP), "alice+blocker", gossh.PublicKeys(r.key), gossh.KeyboardInteractive(answer))
		assert.EqualValues(t, 1, asked)
		assert.Zero(t, r.front.logins.open.Load())
	})
}

// limitEnv serves a front of its own on TCP; wrap is the PROXY protocol of its listener.
func limitEnv(t *testing.T, wrap bool) (*sshEnv, *sshFront) {
	t.Helper()
	e := newSSHEnv(t, Config{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	f := e.front(Config{}, e.host)
	e.addr = e.serve(t, f, wrapListener(ln, wrap))
	return e, f
}

// At the limit a new connection is closed without a word on every input, and
// one that is signed in goes on.
func TestLoginRefusedConnectionClosed(t *testing.T) {
	e, f := limitEnv(t, false)
	ws := e.serveWS(t, f)
	before := e.client(t, "alice+db")
	require.Zero(t, f.logins.open.Load())
	f.logins.open.Store(loginsMax)

	for input, dial := range map[string]func() (net.Conn, error){
		"tcp": func() (net.Conn, error) { return net.Dial("tcp", e.addr) },
		"ws":  func() (net.Conn, error) { return wsDial(t, ws) },
	} {
		c, err := dial()
		require.NoError(t, err, input)
		require.NoError(t, c.SetReadDeadline(time.Now().Add(5*time.Second)))
		got, err := io.ReadAll(c)
		require.NotErrorIs(t, err, os.ErrDeadlineExceeded, input)
		require.Empty(t, got, "%s: not even the version line", input)
		_ = c.Close()
	}
	_, code := run(t, before, false, "uptime")
	require.Zero(t, code, "a signed in connection opens sessions at the limit")

	f.logins.open.Store(0)
	_, code = run(t, e.client(t, "alice+db"), false, "uptime")
	require.Zero(t, code)
}

func TestLoginRefusedRelayStreamClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newRelayEnv(t, newPipeEnv(t, 10))
		r.front.logins.open.Store(loginsMax)
		s := r.relay(t, relayIP)
		synctest.Wait()
		assert.True(t, s.isClosed())
		assert.Empty(t, s.sent)
		assert.EqualValues(t, loginsMax, r.front.logins.open.Load())
	})
}

// 300 people behind one balancer sign in at the same moment: all of them get in.
// Past loginsFree a few may be refused by chance; they connect again, as people do.
func TestLoginsBehindBalancer(t *testing.T) {
	const people = 300
	e, f := limitEnv(t, true)
	signIn := func() (gossh.Conn, error) {
		c, err := net.Dial("tcp", e.addr)
		if err != nil {
			return nil, err
		}
		if _, err := io.WriteString(c, "PROXY TCP4 203.0.113.7 127.0.0.1 5555 2222\r\n"); err != nil {
			return nil, err
		}
		cc, chans, reqs, err := gossh.NewClientConn(c, e.addr, e.conf("alice+db"))
		if err != nil {
			return nil, err
		}
		return gossh.NewClient(cc, chans, reqs), nil
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range people {
		wg.Go(func() {
			<-start
			c, err := signIn()
			for try := 1; err != nil && try < 10; try++ {
				time.Sleep(100 * time.Millisecond)
				c, err = signIn()
			}
			if !assert.NoError(t, err) {
				return
			}
			t.Cleanup(func() { _ = c.Close() })
			_, _, err = c.SendRequest("ping@werbot", true, nil)
			assert.NoError(t, err)
		})
	}
	close(start)
	wg.Wait()
	require.Zero(t, f.logins.open.Load(), "people who are signed in hold no place")
}
