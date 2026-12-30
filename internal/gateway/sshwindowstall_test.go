package gateway

import (
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// lostConn is a connection of person with a shed channel that still holds input: 32 MiB in
// the budget.
func lostConn(b *windowBudget, person uuid.UUID) *connWindow {
	cw := aConn(b, person)
	ch := &windowChannel{cw: cw, budget: b, drainPerson: person}
	cw.wireIn.Store(20 << 20)
	b.shed[ch] = struct{}{}
	return cw
}

// aConn is a connection of person.
func aConn(b *windowBudget, person uuid.UUID) *connWindow {
	cw := &connWindow{conn: &fakeCloser{}}
	b.registerConn(cw, person)
	return cw
}

// Over the ceiling, every connection that lost a channel and whose client took nothing for
// windowStallMax closes, all in one pass and once. The log names the people.
func TestWindowStalledConnectionsClose(t *testing.T) {
	var log strings.Builder
	b := heldBudget() // the highest ceiling is 72 MiB
	b.attachMetrics(nil, slog.New(slog.NewTextHandler(&log, nil)))
	alice, bob, start := uuid.New(), uuid.New(), time.Now()
	pass := func(after time.Duration) []*connWindow {
		channels, conns := b.recomputeAndEvict(start.Add(after))
		require.Empty(t, channels)
		return conns
	}
	first := []*connWindow{lostConn(b, alice), lostConn(b, alice), lostConn(b, bob)}
	for _, cw := range first {
		cw.wireIn.Store(13 << 20)
	}
	require.Empty(t, pass(0))
	require.Greater(t, b.pinned.Load(), b.hotCeil())
	require.Less(t, b.pinned.Load(), b.otherCeil(), "not everybody waits")
	require.Empty(t, pass(windowStallMax-1))
	require.Empty(t, log.String())
	assert.ElementsMatch(t, first, pass(windowStallMax))
	assert.Empty(t, pass(2*windowStallMax), "once")
	assert.Equal(t, 2, strings.Count(log.String(), "did not empty in time"), "a line for a person")
	assert.Contains(t, log.String(), "user_id="+alice.String()+" connections=2")
	assert.Contains(t, log.String(), "user_id="+bob.String()+" connections=1")
}

// Over the highest ceiling everybody waits: a second after they lost a channel connections go,
// also when their clients take something, the biggest first and no more than are needed.
func TestWindowHoldersGoWhenEverybodyWaits(t *testing.T) {
	b, start := heldBudget(), time.Now() // the highest ceiling is 72 MiB
	var conns []*connWindow
	for _, wire := range []int64{10 << 20, 20 << 20, 16 << 20, 14 << 20} { // 96 MiB in the budget
		cw := lostConn(b, uuid.New())
		cw.wireIn.Store(wire)
		conns = append(conns, cw)
	}
	pass := func(after time.Duration) []*connWindow {
		for _, cw := range conns {
			cw.written.Add(1 << 20)
		}
		_, closed := b.recomputeAndEvict(start.Add(after))
		return closed
	}
	require.Empty(t, pass(0))
	require.Greater(t, b.pinned.Load(), b.otherCeil())
	require.Empty(t, pass(windowStallAll-1))
	closed := pass(windowStallAll)
	require.Len(t, closed, 1)
	assert.Same(t, conns[1], closed[0])
	assert.Empty(t, pass(2*windowStallAll), "it is on its way, and enough")
	conns[2].wireIn.Add(20 << 20)
	closed = pass(3 * windowStallAll)
	require.Len(t, closed, 1)
	assert.Same(t, conns[2], closed[0])
}

// A client that takes its output slowly keeps its connection under the ceiling, but not without end.
func TestWindowDrainEnds(t *testing.T) {
	b, start := heldBudget(), time.Now()
	cw := lostConn(b, uuid.New())
	for after := time.Duration(0); after < windowDrainMax; after += time.Second {
		cw.written.Add(1 << 20)
		_, conns := b.recomputeAndEvict(start.Add(after))
		require.Empty(t, conns)
	}
	_, conns := b.recomputeAndEvict(start.Add(windowDrainMax))
	assert.Len(t, conns, 1)
}

// A connection whose client stands still for longer closes only when all of it holds.
func TestWindowStandingClientLives(t *testing.T) {
	const still = 3 * windowStallMax
	person := uuid.New()
	for name, tc := range map[string]struct {
		others int // connections whose clients take something; over the ceiling with it
		conn   func(b *windowBudget) *connWindow
		step   func(cw *connWindow)
		want   bool
	}{
		"control":         {1, func(b *windowBudget) *connWindow { return lostConn(b, person) }, nil, true},
		"below ceiling":   {0, func(b *windowBudget) *connWindow { return lostConn(b, person) }, nil, false},
		"lost no channel": {2, func(b *windowBudget) *connWindow { return aConn(b, person) }, nil, false},
		"takes a little":  {1, func(b *windowBudget) *connWindow { return lostConn(b, person) }, func(cw *connWindow) { cw.written.Add(1) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			b := heldBudget()
			var others []*connWindow
			for range tc.others {
				others = append(others, lostConn(b, uuid.New()))
			}
			cw, start := tc.conn(b), time.Now()
			var closed []*connWindow
			for after := time.Duration(0); after <= still; after += windowStallMax / 2 {
				for _, other := range others {
					other.written.Add(1)
				}
				if tc.step != nil {
					tc.step(cw)
				}
				_, conns := b.recomputeAndEvict(start.Add(after))
				closed = append(closed, conns...)
			}
			if tc.want {
				assert.Equal(t, []*connWindow{cw}, closed)
			} else {
				assert.Empty(t, closed)
			}
		})
	}
}

// The same with real connections and passes, beside a connection of another person. What fills
// the budget is input that nobody read, each byte counted once.
func TestWindowStallOverSSH(t *testing.T) {
	// Each client sends 2 MiB, together 22 MiB in the budget and at most 25 with what their
	// connections cost without a session: between its ceilings.
	const limit, clients = 17 << 20, 7
	for name, tc := range map[string]struct {
		still func(dc *deafConn)
		below bool // the ceiling
		lives bool
	}{
		"takes nothing": {still: func(dc *deafConn) { dc.deaf.Store(true) }},
		"reads slowly": {still: func(dc *deafConn) {
			dc.pause.Store(int64(32 * time.Millisecond))
			dc.slow.Store(true)
		}, lives: true},
		"stands still for longer below the ceiling": {still: func(dc *deafConn) {
			dc.deaf.Store(true)
			time.AfterFunc(windowStallMax+3*time.Second, dc.wake)
		}, below: true, lives: true},
	} {
		t.Run(name, func(t *testing.T) {
			b := newTestBudget(limit)
			stop := make(chan struct{})
			defer close(stop)
			go b.run(stop)
			e := inputSSH(t, b, clients)
			alice := e.m["u1"]
			other, err := e.dial("bob", e.keys["bob"])
			require.NoError(t, err)
			defer other.Close() //nolint:errcheck // closed by the test
			n, size := clients, windowChannelWindowSize
			if tc.below {
				n, size = 1, 2*windowStuckMin
			}
			var conns []*connWindow
			var inputs []io.Writer
			for range n {
				cw, in := e.stallClient(t, b, tc.still)
				conns, inputs = append(conns, cw), append(inputs, in)
			}
			waitFull(t, conns, !tc.lives || tc.below)
			for _, in := range inputs {
				go func() { _, _ = in.Write(make([]byte, size)) }()
			}
			evicted := int64(1)
			if tc.below {
				evicted++ // and the crowd
				require.Eventually(t, func() bool { return b.unreadOf(alice) > int64(size) }, 5*time.Second, time.Millisecond)
				crowd(b, alice)
				b.triggerEvict()
			}
			require.Eventually(t, func() bool { return b.evictedOf(alice) >= evicted }, 5*time.Second, time.Millisecond, "a connection loses a channel")

			var longest, held time.Duration // held: how long a shed channel was not freed
			var most, unread int64
			for begin := time.Now(); time.Since(begin) < windowStallMax+3*time.Second; time.Sleep(20 * time.Millisecond) {
				start := time.Now()
				if b.holdsShed() {
					held = start.Sub(begin)
				}
				most, unread = max(most, b.pinned.Load()), max(unread, b.unreadOf(alice))
				requireAlive(t, other)
				longest = max(longest, time.Since(start))
			}
			left := len(b.connsOf(alice))
			t.Logf("another person waited %v at most; charged %d KiB at most, %d KiB of it unread input; held for %v; %d of %d connections live", longest, most>>10, unread>>10, held, left, n)
			if !tc.below {
				require.Greater(t, most, b.hotCeil(), "positive control: over the ceiling")
				require.Greater(t, unread, b.limit, "positive control: by input")
				require.Less(t, most, b.otherCeil(), "nobody else waits")
			}
			if tc.lives {
				require.Greater(t, held, windowStallMax, "positive control: the clients held the close up")
				assert.Equal(t, n, left, "the connections live")
			} else {
				assert.Less(t, left, n, "connections close")
				assert.Less(t, longest, 3*time.Second, "another person waited")
			}
		})
	}
}

// A client that takes its output slowly gets to the close that waits behind it and keeps its
// connection. One that takes next to nothing, or stops, does not.
func TestWindowSlowClientGetsToTheClose(t *testing.T) {
	const takes = time.Minute
	for name, tc := range map[string]struct {
		rate int // bytes in a second
		want time.Duration
	}{
		"50 KB/s":       {rate: 50_000, want: takes + 2*windowDrainGrace}, // it stopped in the middle of a grace
		"1 KB/s":        {rate: 1000, want: windowDrainGrace},
		"takes nothing": {want: windowDrainGrace},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, released := time.Now(), make(chan struct{})
				cw := &connWindow{conn: &releasingCloser{released: released}}
				ch := &windowChannel{Channel: blockingChannel{released: released}, cw: cw}
				ch.evictDrain(windowDrainGrace)
				go func() {
					for range int((takes + windowDrainGrace/2) / time.Second) {
						time.Sleep(time.Second)
						cw.written.Add(int64(tc.rate))
					}
				}()
				<-released
				assert.Equal(t, tc.want, time.Since(start))
				time.Sleep(2 * takes)
			})
		})
	}
}

// Clients of many people that take their output slowly hold as much as the budget gives, and nobody
// of them is over a quarter of it. The input of another person goes on all the same.
func TestWindowSlowHoldersOfManyPeople(t *testing.T) {
	const limit, people = 16 << 20, 12 // each sends 2 MiB, together 38 MiB in the budget
	b := newTestBudget(limit)
	stop := make(chan struct{})
	defer close(stop)
	go b.run(stop)
	e := inputSSH(t, b, people)
	other, err := e.dial("bob", e.keys["bob"])
	require.NoError(t, err)
	defer other.Close() //nolint:errcheck // closed by the test
	var inputs []io.Writer
	for range people {
		cw, in := e.stallClient(t, b, func(dc *deafConn) {
			dc.pause.Store(int64(32 * time.Millisecond))
			dc.slow.Store(true)
		})
		b.mu.Lock()
		b.conns[cw].person = uuid.New()
		b.mu.Unlock()
		inputs = append(inputs, in)
	}
	for _, in := range inputs {
		go func() { _, _ = in.Write(make([]byte, windowChannelWindowSize)) }()
	}
	var longest time.Duration
	var most int64
	for begin := time.Now(); time.Since(begin) < 8*time.Second; time.Sleep(20 * time.Millisecond) {
		start := time.Now()
		requireAlive(t, other)
		longest, most = max(longest, time.Since(start)), max(most, b.pinned.Load())
	}
	b.mu.Lock()
	left := len(b.conns) - 1
	b.mu.Unlock()
	t.Logf("another person waited %v at most; charged %d KiB at most; %d of %d connections live", longest, most>>10, left, people)
	require.Less(t, left, people, "positive control: over the highest ceiling, only there such a client goes")
	assert.Less(t, longest, 3*time.Second, "another person waited") // 1 s and what the host adds
	assert.Greater(t, left, people/4, "no more go than are needed")
}

// stallSocket is the size of the send buffer to a stallClient, less than the window of its
// session: the output waits in a write, and a close behind it.
const stallSocket = 512 << 10

// stallClient is a client that still makes stand still before the output of its session fills
// the sockets. It returns the input of the session, which nobody reads.
func (e *sshEnv) stallClient(t *testing.T, b *windowBudget, still func(dc *deafConn)) (*connWindow, io.Writer) {
	t.Helper()
	known := b.connsOf(e.m["u1"])
	c, dc := e.deafClient(t)
	conns := b.connsOf(e.m["u1"])
	i := slices.IndexFunc(conns, func(cw *connWindow) bool { return !slices.Contains(known, cw) })
	require.GreaterOrEqual(t, i, 0)
	require.NoError(t, conns[i].conn.(*net.TCPConn).SetWriteBuffer(stallSocket))
	require.NoError(t, dc.Conn.(*net.TCPConn).SetReadBuffer(stallSocket/32)) // small steps: it is asked for more often than once in windowStallMax
	in := startInput(t, c, "output")
	still(dc)
	_, err := in.Write([]byte{1})
	require.NoError(t, err)
	return conns[i], in
}

// waitFull waits until the output fills the sockets of conns; still: their clients take
// nothing of it, also after the kernel asked them again.
func waitFull(t *testing.T, conns []*connWindow, still bool) {
	t.Helper()
	last, since := make([]outputProgress, len(conns)), time.Now()
	require.Eventually(t, func() bool {
		full := true
		for i, cw := range conns {
			now := outputProgress{cw.written.Load(), sendQueueOf(cw.conn)}
			full = full && now.queued > stallSocket/2
			if now != last[i] {
				last[i], since = now, time.Now()
			}
		}
		return full && (!still || time.Since(since) > time.Second/2)
	}, 20*time.Second, 10*time.Millisecond, "the output fills the sockets")
}

// connsOf are the connections of person.
func (b *windowBudget) connsOf(person uuid.UUID) []*connWindow {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*connWindow
	for cw, tr := range b.conns {
		if tr.person == person {
			out = append(out, cw)
		}
	}
	return out
}

// unreadOf is the charge for what the connections of person sent and nobody read, each byte
// counted once.
func (b *windowBudget) unreadOf(person uuid.UUID) int64 {
	var sum int64
	for _, cw := range b.connsOf(person) {
		sum += cw.wireIn.Load() - cw.payloadRead.Load() - cw.dropped.Load()
	}
	return sum * windowKNum / windowKDen
}

// holdsShed reports whether a shed channel is not freed yet.
func (b *windowBudget) holdsShed() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.shed) > 0
}

// crowd is a channel of person that fills b until a pass takes it. It is in use, so the
// channels of person that are not go with it.
func crowd(b *windowBudget, person uuid.UUID) *windowChannel {
	cw := &connWindow{}
	ch := &windowChannel{cw: cw, budget: b}
	ch.slotted.Store(true)
	ch.lastEmpty.Store(time.Now().Add(time.Hour).UnixNano())
	cw.wireIn.Store(windowCapPerChannel)
	b.register(cw, ch, person)
	return ch
}

// What the socket still holds for a client tells that it takes something, also while no write
// returns.
func TestSendQueue(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close() //nolint:errcheck // a test listener
	client, err := net.Dial("tcp", ln.Addr().String())
	require.NoError(t, err)
	defer client.Close() //nolint:errcheck // a test connection
	server, err := ln.Accept()
	require.NoError(t, err)
	defer server.Close() //nolint:errcheck // a test connection
	cw := &connWindow{conn: server}
	go func() { _, _ = windowConn{Conn: server, cw: cw}.Write(make([]byte, 64<<20)) }()
	var last int
	require.Eventually(t, func() bool {
		n := sendQueueOf(cw.conn)
		same := n > 0 && n == last
		last = n
		return same
	}, 5*time.Second, 100*time.Millisecond, "the socket is full")
	_, err = io.CopyN(io.Discard, client, 1<<20)
	require.NoError(t, err)
	assert.Eventually(t, func() bool { return sendQueueOf(cw.conn) != last }, time.Second, time.Millisecond)
	assert.Zero(t, cw.written.Load())
	assert.Equal(t, -1, sendQueueOf(&fakeCloser{}))
}
