package gateway

import (
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

const unansweredReason = "too many channels wait for the client"

// closedChannels ends n channels of one session on c with end; answer has the client answer
// for one. b, nil for none, counts the MiB of input that each of them holds.
func (c *leftConn) closedChannels(b *windowBudget, n int, end func(*windowChannel)) (answer []func()) {
	cl := newSSHClient()
	for range n {
		ch := &windowChannel{Channel: closedAtOnce{}, cw: &connWindow{}, budget: b}
		ch.client.Store(cl)
		ch.idle.Store(c.idle)
		c.idle.hold(cl)
		if b != nil {
			b.register(ch.cw, ch, uuid.Nil)
			ch.cw.wireIn.Store(1 << 20)
		}
		end(ch)
		answer = append(answer, func() { ch.over(false) })
	}
	return answer
}

// closedAtOnce is an empty channel whose Close returns at once.
type closedAtOnce struct{ gossh.Channel }

func (closedAtOnce) Read([]byte) (int, error) { return 0, io.EOF }
func (closedAtOnce) Close() error             { return nil }

func closes(ch *windowChannel) { _ = ch.Close() }
func evicts(ch *windowChannel) { ch.evictDrain(windowDrainGrace) }

// A connection may hold some channels whose close its client does not answer, and any number
// for as long as windowAnswerGrace. A session that runs does not change that.
func TestUnansweredChannels(t *testing.T) {
	for name, f := range map[string]func(t *testing.T, c *leftConn){
		"as many as the bound": func(t *testing.T, c *leftConn) {
			c.closedChannels(nil, windowMaxUnanswered, closes)
			c.requireStays(t)
		},
		"one more": func(t *testing.T, c *leftConn) {
			c.closedChannels(nil, windowMaxUnanswered+1, closes)
			c.requireClosesIn(t, 30*time.Second, unansweredReason)
		},
		"evicted while the handler holds them": func(t *testing.T, c *leftConn) {
			c.closedChannels(nil, windowMaxUnanswered+1, evicts)
			c.requireClosesIn(t, 30*time.Second, unansweredReason)
		},
		"shed, then closed by the handler": func(t *testing.T, c *leftConn) {
			answer := c.closedChannels(nil, 40, func(ch *windowChannel) { evicts(ch); closes(ch) })
			time.Sleep(windowAnswerGrace + time.Second)
			synctest.Wait()
			assert.Equal(t, 40, c.idle.late, "each counts once")
			for _, a := range answer {
				a()
			}
			assert.Zero(t, c.idle.late)
			c.requireStays(t)
		},
		"many at once, answered over a slow and full link": func(t *testing.T, c *leftConn) {
			answer := c.closedChannels(nil, 200, closes)
			time.Sleep(windowAnswerGrace - time.Second) // far more than the 10 s of an end that took the access
			for _, a := range answer {
				a()
			}
			c.requireStays(t)
			assert.Zero(t, c.idle.late)
		},
		"late answers make room": func(t *testing.T, c *leftConn) {
			answer := c.closedChannels(nil, windowMaxUnanswered, closes)
			time.Sleep(time.Minute)
			answer[0]()
			c.closedChannels(nil, 1, closes)
			c.requireStays(t)
			c.closedChannels(nil, 1, closes)
			c.requireClosesIn(t, windowAnswerGrace, unansweredReason)
		},
		"their input counts all the time": func(t *testing.T, c *leftConn) {
			const channels = 200
			b := newTestBudget(1 << 40)
			answer := c.closedChannels(b, channels, closes)
			for range int(windowAnswerGrace/time.Second) - 1 {
				time.Sleep(time.Second)
				b.sweep(time.Now())
				require.GreaterOrEqual(t, b.total(), int64(channels<<20))
			}
			for _, a := range answer {
				a()
			}
			require.Zero(t, b.total())
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				c := newLeftConn(0)
				c.start()
				f(t, c)
			})
		})
	}
}

// A pass may shed a channel as soon as the budget knows it, before its connection is set.
func TestShedWhileChannelOpens(t *testing.T) {
	c, b := newLeftConn(0), newTestBudget(1)
	ctx := connContext{cw: &connWindow{budget: b}, idle: c.idle}
	var passes sync.WaitGroup
	stop := make(chan struct{})
	passes.Go(func() {
		for !closed(stop) {
			b.drainVictims(b.recomputeAndEvict(time.Now()))
		}
	})
	for range 200 {
		ch := holdWindow(ctx, quietChannel{closedAtOnce{}}, newSSHClient())
		_ = ch.Close()
		ch.over(false)
	}
	close(stop)
	passes.Wait()
	assert.Zero(t, c.idle.late)
	assert.Empty(t, c.idle.held)
}

// Only the wait for that answer is longer: a client has 10 s to let go of a session whose
// access is gone.
func TestSSHFrontGraces(t *testing.T) {
	f := newSSHFront(Config{}, nil, nil)
	assert.Equal(t, []time.Duration{10 * time.Second, 30 * time.Second}, []time.Duration{f.stuckGrace, f.answerGrace})
}

// relaysTo is a connector whose streams go to addr, both ways, as those of a tcp resource.
func relaysTo(addr string) func(ctx context.Context, s *Session) error {
	return func(ctx context.Context, s *Session) error {
		if s.Stream == nil {
			return flood(ctx, s)
		}
		target, err := net.Dial("tcp", addr)
		if err != nil {
			return err
		}
		sctx, stop := context.WithCancel(ctx)
		defer stop()
		defer context.AfterFunc(sctx, func() { _ = s.Stream.Close(); _ = target.Close() })()
		g := NewGuard(stop, s.Secret)
		g.Go(func() error { _, err := CopyBuffer(target, s.Stream); return err })
		g.Go(func() error { _, err := CopyBuffer(s.Stream, target); return err })
		return g.Wait()
	}
}

// closingEnv is a connection with a session and many streams, which end all at once.
type closingEnv struct {
	*sshEnv
	c         *gossh.Client
	transport *deafConn
	out       io.Reader       // of the session beside the streams
	open      []gossh.Channel // the streams at the client
	ids       []uuid.UUID     // their sessions
	targets   []*net.TCPConn  // the streams at the target
}

func newClosingEnv(t *testing.T) *closingEnv {
	t.Helper()
	const channels = 200
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	cfg := Config{MaxSessions: channels + 1}
	withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec, KindStream}, serve: relaysTo(ln.Addr().String())})
	e := &closingEnv{sshEnv: newSSHEnv(t, cfg)}
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, sshPolicies, nil, res{"rflood", "flood", "flood"}))
	e.serveBudget(t, cfg, 2*stuckGraceTest, newTestBudget(1<<40))
	e.c, e.transport = e.deafClient(t)
	s, err := e.c.NewSession()
	require.NoError(t, err)
	e.out, err = s.StdoutPipe()
	require.NoError(t, err)
	beside := e.opened(t, func() { require.NoError(t, s.Start("long")) })
	for range channels {
		ch, reqs, err := e.c.OpenChannel("direct-tcpip", gossh.Marshal(fwdOpen{"10.0.0.5", 1, "127.0.0.1", 1}))
		require.NoError(t, err)
		go gossh.DiscardRequests(reqs)
		target, err := ln.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { _ = target.Close() })
		e.open, e.targets = append(e.open, ch), append(e.targets, target.(*net.TCPConn))
	}
	for _, id := range e.p.active.ids() {
		if id != beside {
			e.ids = append(e.ids, id)
		}
	}
	require.Len(t, e.ids, channels)
	return e
}

// terminate has the gateway end the streams.
func (e *closingEnv) terminate(*testing.T) {
	for _, id := range e.ids {
		e.p.active.Terminate(id, "max_duration")
	}
}

// reset has the target end the streams, as one that restarts.
func (e *closingEnv) reset(t *testing.T) {
	t.Helper()
	for _, c := range e.targets {
		require.NoError(t, c.SetLinger(0))
		require.NoError(t, c.Close())
	}
}

// The same on a real connection, with a session beside the channels. The connection stays
// when the client answers late but in time, and closes when it does not. When the gateway
// ends the streams, the bound of the calls left behind acts first, after a shorter wait.
func TestClosedChannelsAtOnce(t *testing.T) {
	const grace = 2 * stuckGraceTest
	for name, tc := range map[string]struct {
		end      func(*closingEnv, *testing.T)
		answered time.Duration
		closes   time.Duration // not answered: after it
		reason   string
	}{
		"by the gateway": {(*closingEnv).terminate, grace / 2, grace, "too many calls wait for the client"},
		"by the target":  {(*closingEnv).reset, 2 * grace, 3 * grace, unansweredReason},
	} {
		t.Run(name+", answered in time", func(t *testing.T) {
			e := newClosingEnv(t)
			e.transport.deaf.Store(true)
			tc.end(e, t)
			time.Sleep(tc.answered)
			e.transport.wake()
			time.Sleep(3 * grace)
			requireAlive(t, e.c)
			n, err := io.Copy(io.Discard, e.out)
			require.NoError(t, err)
			require.EqualValues(t, longOutput, n, "the session beside them goes on")
			require.Eventually(t, func() bool { return len(e.p.active.ids()) == 0 }, 5*time.Second, 5*time.Millisecond)
		})
		t.Run(name+", not answered", func(t *testing.T) {
			e := newClosingEnv(t)
			for _, ch := range e.open {
				mute(ch)
			}
			gone := make(chan struct{})
			go func() { defer close(gone); _ = e.c.Wait() }()
			began := time.Now()
			tc.end(e, t)
			select {
			case <-gone:
			case <-time.After(10 * time.Second):
				t.Fatal("the connection stays")
			}
			assert.GreaterOrEqual(t, time.Since(began), tc.closes)
			assert.Contains(t, e.log.String(), tc.reason)
		})
	}
}

// Connections to a remote forward count like any other channel.
func TestUnansweredForwardedChannels(t *testing.T) {
	accepted := make(chan gossh.Channel, windowMaxUnanswered+1)
	e, c, _ := slotsSSH(t, func(nc gossh.NewChannel) {
		if ch, reqs, err := nc.Accept(); err == nil {
			go gossh.DiscardRequests(reqs)
			accepted <- ch
		}
	})
	require.True(t, sendForward(t, c, tcpipForward, "localhost", 8730))
	rf := loadForward(t, 8730)
	gone := make(chan struct{})
	go func() { defer close(gone); _ = c.Wait() }()
	for range windowMaxUnanswered + 1 {
		require.False(t, closed(gone))
		st := openRetry(t, rf)
		mute(<-accepted)
		require.NoError(t, st.Close())
	}
	select {
	case <-gone:
	case <-time.After(10 * time.Second):
		t.Fatal("the connection stays")
	}
	assert.Contains(t, e.log.String(), unansweredReason)
}
