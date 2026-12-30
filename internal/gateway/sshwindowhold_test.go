package gateway

import (
	"net"
	"reflect"
	"testing"
	"time"
	"unsafe"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// holdSSH is an SSH front over "flood" for three sessions at a time, with the window budget b.
func holdSSH(t *testing.T, b *windowBudget) *sshEnv {
	t.Helper()
	cfg := Config{MaxSessions: 3}
	withConnector(t, funcConn{typ: "flood", kinds: []Kind{KindExec, KindStream}, serve: flood})
	e := newSSHEnv(t, cfg)
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, sshPolicies, nil, res{"rflood", "flood", "flood"}))
	return e.serveBudget(t, cfg, stuckGraceTest, b)
}

// serveBudget serves e on a front with grace and the window budget b.
func (e *sshEnv) serveBudget(t *testing.T, cfg Config, grace time.Duration, b *windowBudget) *sshEnv {
	t.Helper()
	f := e.front(cfg, e.host)
	f.stuckGrace, f.answerGrace, f.leftWait, f.window = grace, 3*grace, 6*grace, b // the ratio of 10 s and 30 s
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	e.addr = e.serve(t, f, ln)
	return e
}

// mute has the client of ch send nothing more on it, not even the answer to a close, as
// OpenSSH does behind a paused pager; the connection goes on. x/crypto always answers, so
// the test tells it that it did.
func mute(ch gossh.Channel) {
	_, _ = ch.SendRequest("lock", false, nil)                                                         // takes the lock of sentClose, as the next one does
	*(*bool)(unsafe.Pointer(reflect.ValueOf(ch).Elem().FieldByName("sentClose").UnsafeAddr())) = true //nolint:gosec // see above
	_, _ = ch.SendRequest("lock", false, nil)
}

// startMuted starts cmd on c with n bytes of input that nobody reads and mutes the channel.
func (e *sshEnv) startMuted(t *testing.T, c *gossh.Client, cmd string, n int) uuid.UUID {
	t.Helper()
	ch, reqs, err := c.OpenChannel("session", nil)
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs)
	id := e.opened(t, func() {
		ok, err := ch.SendRequest("exec", true, gossh.Marshal(struct{ Command string }{cmd}))
		require.NoError(t, err)
		require.True(t, ok)
	})
	_, err = ch.Write(make([]byte, n))
	require.NoError(t, err)
	mute(ch)
	return id
}

// endMuted ends session id with reason; its client does not answer.
func (e *sshEnv) endMuted(t *testing.T, id uuid.UUID, reason string) {
	t.Helper()
	e.p.active.Terminate(id, reason)
	e.requireFreed(t, id, reason)
}

// theConn is the only connection b knows.
func theConn(t *testing.T, b *windowBudget) *connWindow {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	require.Len(t, b.conns, 1)
	for cw := range b.conns {
		return cw
	}
	return nil
}

// Channels whose sessions are over and whose client does not answer the close keep their
// input. MaxSessions does not bound them, so the budget and the channel count must.
func TestWindowHoldsEndedChannels(t *testing.T) {
	const channels = 40
	run := func(t *testing.T, b *windowBudget, input int) (*connWindow, int64, *gossh.Client) {
		e := holdSSH(t, b)
		c, _ := e.deafClient(t)
		cw := theConn(t, b)
		before := sshWindowHeap()
		for range channels {
			e.endMuted(t, e.startMuted(t, c, "wait", input), "max_duration")
		}
		return cw, sshWindowHeap() - before, c
	}
	t.Run("counted", func(t *testing.T) {
		b := newTestBudget(1 << 40)
		cw, held, c := run(t, b, windowChannelWindowSize)
		require.Greater(t, held, int64(channels*windowChannelWindowSize), "the channels hold their input")
		assert.Greater(t, b.total(), held, "the budget shows it")
		assert.EqualValues(t, channels, cw.chans.Load())
		requireAlive(t, c)
		b.mu.Lock()
		assert.False(t, hasSession(b.conns[cw]), "no session slot bounds them")
		b.mu.Unlock()

		require.NoError(t, c.Close())
		require.Eventually(t, func() bool { return b.total() == 0 && cw.chans.Load() == 0 }, 5*time.Second, 5*time.Millisecond, "nothing is left of the connection")
	})
	t.Run("evicted", func(t *testing.T) {
		const limit = 48 << 20
		b := newTestBudget(limit)
		cw, held, c := run(t, b, windowChannelWindowSize)
		assert.Less(t, held, int64(limit), "eviction frees the input")
		b.drainVictims(b.recomputeAndEvict(time.Now()))
		require.Eventually(t, func() bool { return b.draining.Load() == 0 && b.total() <= limit }, 5*time.Second, 5*time.Millisecond, "freed without the answer of the client")
		assert.EqualValues(t, channels, cw.chans.Load(), "x/crypto still has them all")
		requireAlive(t, c)
	})
	t.Run("one pass starts the next", func(t *testing.T) { // it sheds less than is enough, and no input comes any more
		const limit = 48 << 20
		b := newTestBudget(limit)
		b.lastReco.Store(time.Now().Add(time.Hour).UnixNano()) // no pass by the input itself
		_, _, c := run(t, b, limit*7/10/channels)              // under the ceiling: it does not wait
		require.Greater(t, b.total(), int64(limit))
		b.drainVictims(b.recomputeAndEvict(time.Now()))
		require.Eventually(t, func() bool { return b.draining.Load() == 0 && b.total() <= limit }, 5*time.Second, 5*time.Millisecond)
		requireAlive(t, c)
	})
}

// A forward whose session is over counts on its connection until its client answered. Its
// handler returned long before.
func TestForwardCountsUntilAnswered(t *testing.T) {
	b := newTestBudget(1 << 40)
	e := holdSSH(t, b)
	c, _ := e.deafClient(t)
	cw := theConn(t, b)
	open := func() (gossh.Channel, uuid.UUID) {
		var ch gossh.Channel
		id := e.opened(t, func() {
			var reqs <-chan *gossh.Request
			var err error
			ch, reqs, err = c.OpenChannel("direct-tcpip", gossh.Marshal(fwdOpen{"10.0.0.5", 1, "127.0.0.1", 1}))
			require.NoError(t, err)
			go gossh.DiscardRequests(reqs)
		})
		return ch, id
	}
	for range 5 {
		ch, id := open()
		mute(ch)
		e.endMuted(t, id, "max_duration")
	}
	require.EqualValues(t, 5, cw.chans.Load())

	_, id := open()
	e.p.active.Terminate(id, "max_duration")
	e.requireFreed(t, id, "max_duration")
	require.Eventually(t, func() bool { return cw.chans.Load() == 5 }, 5*time.Second, time.Millisecond, "an answered one is counted out")
}

// fwdOpen is the open data of a direct-tcpip channel.
type fwdOpen struct {
	Host       string
	Port       uint32
	OriginHost string
	OriginPort uint32
}

// A channel leaves the counts whoever closes it first, and also when no session began.
func TestWindowChannelLeaves(t *testing.T) {
	b := newTestBudget(1 << 40)
	e := holdSSH(t, b)
	c, _ := e.deafClient(t)
	cw := theConn(t, b)
	gone := func(what string) {
		t.Helper()
		require.Eventually(t, func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			return len(b.conns[cw].channels) == 0 && cw.chans.Load() == 0
		}, 5*time.Second, time.Millisecond, what)
	}
	open := func(typ string) gossh.Channel {
		ch, reqs, err := c.OpenChannel("session", nil)
		require.NoError(t, err)
		go gossh.DiscardRequests(reqs)
		if typ != "" {
			_, err = ch.SendRequest(typ, true, gossh.Marshal(struct{ V string }{"wait"}))
			require.NoError(t, err)
		}
		return ch
	}
	_, code := run(t, c, false, "done")
	require.Zero(t, code)
	gone("the session ended by itself")
	require.NoError(t, open("").Close())
	gone("no request")
	require.NoError(t, open("subsystem").Close())
	gone("a subsystem nobody serves")
	require.NoError(t, open("exec").Close())
	gone("the client left first")
	_, _, err := c.OpenChannel("direct-tcpip", []byte("x"))
	require.Error(t, err)
	gone("refused")
}

// A client that closes its channel leaves the input the gateway has not passed on yet: it
// counts until the gateway is done with the channel too.
func TestWindowCountsInputOfClosedClient(t *testing.T) {
	b := newTestBudget(1 << 40)
	cw := &connWindow{}
	b.registerConn(cw, uuid.Nil)
	base := b.total()
	wc := &windowChannel{Channel: quietChannel{&blockedChannel{free: make(chan struct{})}}, cw: cw, budget: b}
	b.register(cw, wc, uuid.Nil)
	cw.wireIn.Store(1 << 20)
	wc.over(false)
	require.Greater(t, wc.occupancy(), int64(1<<20))
	require.Greater(t, b.total(), base+1<<20)
	go func() { _ = wc.Close() }() // its client is gone or not: it need not return
	require.Eventually(t, func() bool { return b.total() < base+1<<20 }, 5*time.Second, time.Millisecond)
}

// The output of a session that is over fit the window of its client exactly. No call waits
// for the client, so nothing but the channel tells that it still holds the session.
func TestFullWindowEndsWithAccess(t *testing.T) {
	forbid := func(t *testing.T, e *sshEnv) {
		e.f.setPolicy(compileTest(t, e.m, sshPolicies+`forbid (principal, action, resource);`, nil, res{"rflood", "flood", "flood"}))
	}
	for name, tc := range map[string]struct {
		reason string
		revoke bool
		wait   time.Duration // 0: the connection stays
	}{
		"a limit":                             {reason: "max_duration"},
		"a limit, then the access is revoked": {reason: "max_duration", revoke: true, wait: leftAccessCheck},
		"terminated":                          {reason: "terminated", wait: stuckGraceTest},
	} {
		t.Run(name, func(t *testing.T) {
			e := holdSSH(t, newTestBudget(1<<40))
			c, _ := e.deafClient(t)
			gone := make(chan struct{})
			go func() { defer close(gone); _ = c.Wait() }()
			id := e.startMuted(t, c, "window", 0)
			require.Eventually(t, func() bool { return e.down(id) == windowChannelWindowSize }, 5*time.Second, time.Millisecond)
			start := time.Now()
			e.endMuted(t, id, tc.reason)
			if tc.revoke {
				forbid(t, e)
			}
			if tc.wait == 0 {
				require.Never(t, func() bool { return closed(gone) }, leftAccessCheck+time.Second, 100*time.Millisecond)
				assert.NotContains(t, e.log.String(), stuckLine)
				return
			}
			select {
			case <-gone:
			case <-time.After(tc.wait + 2*time.Second):
				t.Fatal("the connection outlives the access")
			}
			assert.GreaterOrEqual(t, time.Since(start), tc.wait-100*time.Millisecond)
			assert.Contains(t, e.log.String(), id.String())
		})
	}
}

// What an evicted channel still drains is taken off the person it was charged to, also when
// it is evicted in the first recompute that sees its connection. A rest charged to nobody
// would keep "nobody" over the threshold, and eviction would look for no other victim.
func TestDrainLeavesNoCharge(t *testing.T) {
	b := newTestBudget(10 << 20)
	cw := &connWindow{}
	ch := &windowChannel{cw: cw, budget: b}
	person := uuid.New()
	b.registerConn(cw, person)
	b.register(cw, ch, person)
	cw.wireIn.Store(10 << 20)
	victims, conns := b.recomputeAndEvict(time.Now())
	require.Equal(t, []*windowChannel{ch}, victims)
	b.recomputeAndEvict(time.Now())
	b.drainVictims(victims, conns)
	assert.Zero(t, b.draining.Load())
	assert.Empty(t, b.drainingBy)
}

// A session of every kind holds a slot, so its connection is no sessionless one that
// eviction may close.
func TestSFTPHoldsSlot(t *testing.T) {
	b := newTestBudget(1 << 40)
	withSSHConnector(t, flood)
	e := newSSHEnv(t, Config{})
	e.m["rflood"] = uuid.New()
	e.f.setPolicy(compileTest(t, e.m, sftpSSHPolicies, nil, res{"rflood", "flood", "ssh"}))
	e.serveBudget(t, Config{}, stuckGraceTest, b)
	c, _ := e.deafClient(t)
	e.flooded(t, c, "sftp")
	cw := theConn(t, b)
	b.mu.Lock()
	defer b.mu.Unlock()
	assert.True(t, hasSession(b.conns[cw]))
}
