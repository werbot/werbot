package gateway

import (
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// The wire counter adds the bytes read off the socket, one add per Read.
func TestWindowConnCountsWire(t *testing.T) {
	a, b := net.Pipe()
	cw := &connWindow{}
	wc := windowConn{Conn: b, cw: cw}
	go func() {
		_, _ = a.Write(make([]byte, 4096))
		_ = a.Close()
	}()
	buf, err := io.ReadAll(wc)
	require.NoError(t, err)
	require.Len(t, buf, 4096)
	require.Equal(t, int64(4096), cw.wireIn.Load())
}

// The channel wrapper counts payload the gateway reads, and drains client
// extended-data so it never accumulates.
func TestWindowChannelCountsAndDrainsStderr(t *testing.T) {
	cw := &connWindow{}
	read := make(chan int64, 1)
	accepted := make(chan struct{})
	c := sshWindowPair(t, func(ch gossh.Channel) {
		wc := newWindowChannel(ch, cw, nil, uuid.Nil) // drains ch.Stderr(), counts payload reads
		close(accepted)
		go func() {
			n, _ := io.Copy(io.Discard, wc) // the gateway relay reads the channel
			read <- n
		}()
	})
	ch, reqs, err := c.OpenChannel("d", nil)
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs)
	<-accepted

	// client writes a lot of EXTENDED data (stderr) that nobody reads except the drain
	runtime.GC()
	h0 := sshWindowHeap()
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 8)
		for i := 0; i < 1<<18; i++ { // 2 MiB of small ext-data packets
			if _, err := ch.Stderr().Write(buf); err != nil {
				return
			}
		}
	}()
	<-done
	time.Sleep(500 * time.Millisecond)
	extHeld := sshWindowHeap() - h0
	require.Less(t, extHeld, int64(2<<20), "client extended-data must be drained, not held (%d KiB)", extHeld>>10)

	// client writes payload; the relay reads it; the counter matches
	payload := make([]byte, 64<<10)
	_, err = ch.Write(payload)
	require.NoError(t, err)
	_ = ch.CloseWrite()
	require.NoError(t, ch.Close())
	n := <-read
	require.Equal(t, int64(len(payload)), n)
	require.Equal(t, int64(len(payload)), cw.payloadRead.Load())
}

func sshWindowHeap() int64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) //nolint:gosec
}

// sshWindowPair is a bare x/crypto server that runs serve per channel, and a client.
// When cw is non-nil the server's socket is wrapped with windowConn so cw.wireIn
// counts the bytes received, as the real gateway does.
func sshWindowPair(t *testing.T, serve func(gossh.Channel)) *gossh.Client {
	return sshWindowPairCW(t, nil, serve)
}

func sshWindowPairCW(t *testing.T, cw *connWindow, serve func(gossh.Channel)) *gossh.Client {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	host := newKey(t)
	go func() {
		nc, err := ln.Accept()
		if err != nil {
			return
		}
		sconn := nc
		if cw != nil {
			cw.conn = nc
			sconn = windowConn{Conn: nc, cw: cw}
		}
		sc := &gossh.ServerConfig{NoClientAuth: true}
		sc.AddHostKey(host)
		_, chans, reqs, err := gossh.NewServerConn(sconn, sc)
		if err != nil {
			return
		}
		go gossh.DiscardRequests(reqs)
		for nch := range chans {
			ch, chreqs, err := nch.Accept()
			if err != nil {
				continue
			}
			go gossh.DiscardRequests(chreqs)
			serve(ch)
		}
	}()
	c, err := gossh.Dial("tcp", ln.Addr().String(), &gossh.ClientConfig{HostKeyCallback: gossh.FixedHostKey(host.PublicKey()), Timeout: 5 * time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close(); _ = ln.Close() })
	return c
}

// base cost is charged, and a stuck channel (never read) is charged
// k*(wireIn since its baseline), capped per channel. No grace: it counts from the start.
func TestWindowBudgetBaseAndStuck(t *testing.T) {
	b := newTestBudget(100 << 20)
	cw := &connWindow{}
	ch := &windowChannel{cw: cw} // baseline 0, never read
	b.register(cw, ch, uuid.Nil)

	// no data yet: only the base cost (one connection + one channel) plus the per-connection transport overhead
	require.Equal(t, int64(windowConnXfer+windowConnBase+windowChannelBase), b.total(), "base cost only")
	cw.wireIn.Store(200 << 20)
	// base + the capped connection wire term + k*200 MiB per channel, clamped at the per-channel cap
	require.Equal(t, int64(windowConnXfer+windowConnBase+windowConnWireCap+windowChannelBase+windowCapPerChannel), b.total())
}

// a channel whose baseline was reset (it emptied) costs ~0 however
// large the connection's cumulative wireIn, so a drained chatty channel never drifts.
func TestWindowBudgetDrainedResetStaysZero(t *testing.T) {
	b := newTestBudget(100 << 20)
	cw := &connWindow{}
	ch := &windowChannel{cw: cw}
	b.register(cw, ch, uuid.Nil)
	cw.wireIn.Store(500 << 20) // 500 MiB received over this connection's life
	ch.resetBaseline()         // the channel just emptied (a short read / blocked read)
	require.Zero(t, ch.occupancy(), "a just-emptied channel holds nothing")
	// more cumulative wire from OTHER drained traffic, but this channel stays empty
	cw.wireIn.Store(900 << 20)
	ch.readSinceEmpty.Store(400 << 20) // it read everything that arrived since the reset
	require.Zero(t, ch.occupancy(), "drained: occupancy measured only since the last emptiness")
	// the channel window is drained (0), leaving the connection base plus the capped wire term and transport overhead
	require.Equal(t, int64(windowConnXfer+windowConnBase+windowConnWireCap+windowChannelBase), b.total())
}

// the blocked-read reset — a Read that has been waiting for data since the
// previous tick means the buffer is empty, so the baseline resets.
func TestWindowBudgetBlockedReadResets(t *testing.T) {
	cw := &connWindow{}
	ch := &windowChannel{cw: cw, Channel: freeChannel{}}
	cw.wireIn.Store(50 << 20)
	ch.readSeq.Store(7)
	ch.inRead.Store(true) // a Read is blocking (empty buffer)
	ch.lastTickSeq.Store(7)
	ch.maybeResetBlocked()
	require.Eventually(t, func() bool { return !ch.asking.Load() }, 5*time.Second, time.Millisecond)
	require.Equal(t, int64(50<<20), ch.baseline.Load(), "a blocked read resets the baseline")
	require.Zero(t, ch.occupancy())
	last := ch.lastEmpty.Load()
	require.Eventually(t, func() bool { ch.maybeResetBlocked(); return ch.lastEmpty.Load() > last }, 5*time.Second, time.Millisecond, "it stays LIVE while nothing comes")
	require.False(t, ch.asking.Load(), "and nothing is asked for it")

	// a stuck channel is NOT in a Read: its relay is blocked downstream, so no reset
	ch2 := &windowChannel{cw: cw}
	ch2.readSeq.Store(3)
	ch2.lastTickSeq.Store(3)
	ch2.inRead.Store(false)
	ch2.maybeResetBlocked()
	require.Equal(t, int64(0), ch2.baseline.Load(), "a stuck channel is not reset")
	require.Positive(t, ch2.occupancy(), "a stuck channel is charged")
}

// the framing of already-read packets is subtracted,
// so an honest transfer whose wire is payload plus per-packet framing holds ~0. A
// mutant that drops the subtraction makes occupancy positive here.
func TestWindowOccupancySubtractsReadFraming(t *testing.T) {
	const packets = 40000 // 40000 full packets ~ 1.25 GiB payload
	cw := &connWindow{}
	ch := &windowChannel{cw: cw}
	payload := int64(packets) * windowMaxPacketPayload
	ch.readSinceEmpty.Store(payload)
	// an honest full-packet transfer: wire = payload + exactly the per-packet framing
	cw.wireIn.Store(payload + int64(packets)*windowMinFrame)
	require.Zero(t, ch.occupancy(), "read-packet framing must not be charged as occupancy")

	// a lower bound: understating the framing (short packets) still cannot undercount,
	// occupancy stays bounded by the cap no matter how inflated the wire is
	cw.wireIn.Store(payload + 1<<30)
	require.LessOrEqual(t, ch.occupancy(), int64(windowCapPerChannel), "occupancy is bounded by the per-channel cap")
}

// Eviction is immediate when the whole budget is over its limit — no
// below-limit patience and no multi-tick hysteresis — and under the limit it evicts
// nobody.
func TestWindowBudgetEvictsImmediately(t *testing.T) {
	b := newTestBudget(8 << 20)
	cw := &connWindow{}
	ch := &windowChannel{cw: cw} // stuck, never read
	b.register(cw, ch, uuid.Nil)
	cw.wireIn.Store(10 << 20) // k*10 MiB capped at 14 MiB > 8 MiB limit: over

	victims, _ := b.recomputeAndEvict(time.Now())
	require.Len(t, victims, 1, "over the limit: evict immediately in one pass")
	require.Same(t, ch, victims[0])

	// a connection under the limit is never touched
	b2 := newTestBudget(100 << 20)
	cw2 := &connWindow{}
	ch2 := &windowChannel{cw: cw2}
	b2.register(cw2, ch2, uuid.Nil)
	cw2.wireIn.Store(1 << 20)
	v2, _ := b2.recomputeAndEvict(time.Now())
	require.Empty(t, v2, "under the limit: no eviction")
}

// fakeCloser records a Close; drainVictims closes each connection on a goroutine of its own.
type fakeCloser struct{ closed atomic.Bool }

func (f *fakeCloser) Close() error { f.closed.Store(true); return nil }

// requireAllClosed waits until n of conns are closed.
func requireAllClosed(t *testing.T, conns []*fakeCloser, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		closed := 0
		for _, fc := range conns {
			if fc.closed.Load() {
				closed++
			}
		}
		return closed == n
	}, 5*time.Second, time.Millisecond)
}

// When the budget is over its limit because of per-connection base cost (many
// sessionless logins), phase 2 closes whole SESSIONLESS connections to the low-water mark.
// A session-bearing connection is never closed — only its flooding channel is shed.
func TestWindowBudgetEvictsSessionlessConnections(t *testing.T) {
	b := newTestBudget(100 << 10) // ~100 KiB; low-water = 85 KiB

	// a protected connection that holds a session (slotted channel): base 0, never closed
	sfc := &fakeCloser{}
	scw := &connWindow{conn: sfc}
	sch := &windowChannel{cw: scw}
	sch.slotted.Store(true)
	b.register(scw, sch, uuid.Nil)

	// 8 sessionless connections, each charged windowConnBase
	var sessionless []*fakeCloser
	for range 8 {
		fc := &fakeCloser{}
		b.registerConn(&connWindow{conn: fc}, uuid.Nil)
		sessionless = append(sessionless, fc)
	}
	require.Greater(t, b.total(), b.limit, "8 sessionless bases exceed the limit")

	chV, connV := b.recomputeAndEvict(time.Now())
	b.drainVictims(chV, connV)
	require.LessOrEqual(t, b.total(), b.limit*windowLowNum/windowLowDen, "phase 2 reached the low-water mark")
	require.True(t, b.admit(), "under the limit after phase 2: reads admitted")

	require.NotEmpty(t, connV)
	requireAllClosed(t, sessionless, len(connV)) // all of them, so none is the one with a session
	require.False(t, sfc.closed.Load(), "a session-bearing connection is never closed whole")
}

// A session connection with many slotless channels (occupancy 0, base only)
// must be sheddable. Phase 1 now ranks by occupancy + slotless-channel base and closes
// those channels, so the budget always returns under the limit for ANY mix and the
// session's own slotted channel survives.
func TestWindowEvictsSlotlessBaseOnSession(t *testing.T) {
	b := newTestBudget(40 << 20)
	cw := &connWindow{}
	session := &windowChannel{cw: cw}
	session.slotted.Store(true) // the session's channel: scores 0, never shed
	b.register(cw, session, uuid.Nil)
	for range 3000 {
		b.register(cw, &windowChannel{cw: cw}, uuid.Nil) // slotless, base only (no window)
	}
	require.Greater(t, b.total(), b.limit, "3000 slotless bases exceed the limit")

	chV, connV := b.recomputeAndEvict(time.Now())
	b.drainVictims(chV, connV)
	require.LessOrEqual(t, b.total(), b.limit, "the invariant: sum is back under the limit")

	b.mu.Lock()
	tr, alive := b.conns[cw]
	survived := alive && hasSession(tr)
	b.mu.Unlock()
	require.True(t, survived, "the session's slotted channel is never shed")
}

// blockingChannel's Close and Read block until released, modelling a client that stopped
// reading its TCP socket so the gateway's close packet cannot be written.
type blockingChannel struct {
	gossh.Channel
	released chan struct{}
}

func (b blockingChannel) Close() error             { <-b.released; return nil }
func (b blockingChannel) Read([]byte) (int, error) { <-b.released; return 0, io.EOF }
func (b blockingChannel) Stderr() io.ReadWriter    { return nil }

type releasingCloser struct {
	once     sync.Once
	released chan struct{}
	closed   atomic.Bool
}

func (r *releasingCloser) Close() error {
	r.once.Do(func() { close(r.released) })
	r.closed.Store(true)
	return nil
}

// evictDrain must not stall the caller when Channel.Close blocks. The grace
// timer starts BEFORE Close and Close runs in its own goroutine, so at grace the whole
// connection is force-closed, which unblocks the stuck Close.
func TestEvictDrainStuckCloseDoesNotStall(t *testing.T) {
	released := make(chan struct{})
	fc := &releasingCloser{released: released}
	wc := &windowChannel{Channel: blockingChannel{released: released}, cw: &connWindow{conn: fc}}

	done := make(chan struct{})
	go func() { wc.evictDrain(100 * time.Millisecond); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("evictDrain stalled on a blocking Close")
	}
	require.Eventually(t, fc.closed.Load, 3*time.Second, 20*time.Millisecond, "grace did not force-close the connection")
}

// eviction stops at the first holder that brings the budget under the 85% low-water
// mark — it does NOT dig deeper and close honest holders needlessly.
func TestWindowBudgetEvictionStopsAtLowWater(t *testing.T) {
	b := newTestBudget(90 * windowConnBase) // low-water = 76 bases
	var fcs []*fakeCloser
	for range 100 {
		fc := &fakeCloser{}
		b.registerConn(&connWindow{conn: fc}, uuid.Nil)
		fcs = append(fcs, fc)
	}
	perConn := int64(windowConnBase + windowConnXfer) // sessionless, no wire: base plus the per-connection transport overhead
	low := b.limit * windowLowNum / windowLowDen
	require.Greater(t, b.total(), b.limit, "100 bases exceed the limit")

	chV, connV := b.recomputeAndEvict(time.Now())
	b.drainVictims(chV, connV)
	total := b.total()
	require.LessOrEqual(t, total, low, "stopped at or under the low-water mark")
	require.Greater(t, total, low-perConn, "did not dig more than one connection below low-water")

	require.Len(t, connV, 100-int(total/perConn), "exactly the excess above low-water")
	requireAllClosed(t, fcs, len(connV))
}

// the throttle is ALIVE — reading is admitted while the live estimate
// (pinned + k×input since the last recompute) stays at or under limit×1.25, and blocked
// past it. The old scheme set b.over after evicting to 85%, so it was never true; this
// guards against that regression.
func TestWindowAdmitLiveEstimate(t *testing.T) {
	b := newTestBudget(40 << 20) // ceiling = 50 MiB
	b.pinned.Store(40 << 20)     // the last recompute measured T = limit
	b.wireSince.Store(0)
	require.True(t, b.admit(), "T=limit with no new input is within the 25% headroom")

	// 7 MiB of new input: k×7 = 11.2 MiB, so T + k×input = 51.2 MiB > 50 MiB ceiling
	b.wireSince.Store(7 << 20)
	require.False(t, b.admit(), "input past the headroom blocks reads (the throttle is alive)")
}

// a drained flood is RELEASED by the next recompute — it measures the real
// remainder (~0) and resets the input term, so the reader proceeds at once. A mutant that
// kept throttling on input volume would leave admit false here.
func TestWindowAdmitReleasesDrainedFlood(t *testing.T) {
	b := newTestBudget(40 << 20)
	cw := &connWindow{}
	ch := &windowChannel{cw: cw}
	ch.slotted.Store(true) // a drained session: occupancy 0, no base
	b.register(cw, ch, uuid.Nil)

	b.pinned.Store(40 << 20)
	b.wireSince.Store(500 << 20) // a flood of input made the live estimate exceed the ceiling
	require.False(t, b.admit(), "the live estimate is over the ceiling")

	b.recomputeAndEvict(time.Now()) // measures the real remainder ~0 and resets the input term
	require.True(t, b.admit(), "a drained flood is admitted once the recompute measures ~0")
}

// The budget aggregates per person. A person whose total exceeds a quarter of
// the budget (the threshold) is the eviction target, even when another person holds
// the single biggest channel below the threshold.
func TestWindowBudgetPerPersonThreshold(t *testing.T) {
	personA, personB := uuid.New(), uuid.New()
	b := newTestBudget(40 << 20) // threshold = 10 MiB
	aChans := map[*windowChannel]bool{}
	mk := func(person uuid.UUID, wire int64) *windowChannel {
		cw := &connWindow{}
		cw.wireIn.Store(wire)
		ch := &windowChannel{cw: cw}
		b.register(cw, ch, person)
		return ch
	}
	// person A: four separate connections, ~8 MiB each, aggregate ~32 MiB (over threshold)
	for i := 0; i < 4; i++ {
		aChans[mk(personA, 5<<20)] = true // k*5 MiB = 8 MiB
	}
	// person B: one bigger single channel (~8.8 MiB) but aggregate under the threshold
	bChan := mk(personB, 5625<<10)
	require.Greater(t, bChan.occupancy(), int64(8<<20), "B's single channel is the global biggest")

	require.Greater(t, b.total(), b.limit, "the budget is over its limit")
	b.mu.Lock()
	chV, _ := b.evictToLowWaterLocked(time.Now())
	b.mu.Unlock()
	require.NotEmpty(t, chV)
	for _, v := range chV {
		require.True(t, aChans[v], "only the over-threshold person A's channels are shed, never B's bigger single channel")
	}
}

// Base cost is charged ONLY for slotless channels and sessionless connections. A
// slotted session (bounded by MaxSessions) adds no base, so 10000 idle sessions do
// not fill the budget.
func TestWindowBudgetBaseCostOnlyWithoutSlot(t *testing.T) {
	b := newTestBudget(1 << 30)
	cw := &connWindow{} // no data: occupancy 0, so total is the base cost alone
	ch := &windowChannel{cw: cw}
	b.register(cw, ch, uuid.Nil)
	require.Equal(t, int64(windowConnXfer+windowConnBase+windowChannelBase), b.total(), "a slotless channel charges base")
	ch.slotted.Store(true)
	require.Equal(t, int64(windowConnXfer), b.total(), "a slotted session charges no base cost, only the per-connection transport overhead")
}

// Eviction breaks ties deterministically — older connection first — never on Go's map
// order, so two channels clamped at the same occupancy always shed in the same order.
func TestWindowBudgetDeterministicTieBreak(t *testing.T) {
	b := newTestBudget(1 << 20)
	older := &windowChannel{cw: &connWindow{}, seq: 1}
	older.cw.wireIn.Store(300 << 20) // clamped at the cap
	newer := &windowChannel{cw: &connWindow{}, seq: 2}
	newer.cw.wireIn.Store(300 << 20)
	b.register(older.cw, older, uuid.Nil)
	time.Sleep(2 * time.Millisecond) // the newer connection starts later
	b.register(newer.cw, newer, uuid.Nil)
	require.Equal(t, int64(windowCapPerChannel), older.occupancy())
	require.Equal(t, int64(windowCapPerChannel), newer.occupancy())
	b.mu.Lock()
	chV, _ := b.evictToLowWaterLocked(time.Now())
	b.mu.Unlock()
	require.NotEmpty(t, chV)
	require.Same(t, older, chV[0], "a tie sheds the older connection first")
}

// An eviction increments werbot_gateway_ssh_window_refused_total and logs once
// per window, and the gauge is registered for scraping.
func TestWindowBudgetMetrics(t *testing.T) {
	reg := metrics.NewRegistry()
	b := newTestBudget(8 << 20)
	b.attachMetrics(reg, slog.New(slog.DiscardHandler))
	cw := &connWindow{}
	ch := &windowChannel{cw: cw} // stuck, no underlying channel: evictDrain is a no-op
	b.register(cw, ch, uuid.Nil)
	cw.wireIn.Store(10 << 20) // over the limit

	ev, _ := b.recomputeAndEvict(time.Now())
	require.Len(t, ev, 1, "over the limit: evict immediately")

	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	body := rec.Body.String()
	require.Contains(t, body, "werbot_gateway_ssh_window_refused_total 1", "the eviction counter advanced")
	require.Contains(t, body, "werbot_gateway_ssh_window_bytes", "the window gauge is registered")
}

// STOP-2: an eviction logs the top holders by charged memory with their share of the budget,
// identified by user_id only (the identifier the session journal already carries, no login or
// other private field), at most once per windowLogEvery.
func TestWindowBudgetEvictionLogsTopHolders(t *testing.T) {
	var buf strings.Builder
	big, small := uuid.New(), uuid.New()
	b := newTestBudget(8 << 20)
	b.attachMetrics(nil, slog.New(slog.NewTextHandler(&buf, nil)))
	mk := func(p uuid.UUID, wire int64) {
		cw := &connWindow{}
		cw.wireIn.Store(wire)
		b.register(cw, &windowChannel{cw: cw}, p)
	}
	mk(big, 10<<20)  // the biggest holder, clamps high
	mk(small, 1<<20) // a smaller holder
	require.Greater(t, b.total(), b.limit, "over the limit")

	ev, _ := b.recomputeAndEvict(time.Now())
	require.NotEmpty(t, ev)
	out := buf.String()
	require.Contains(t, out, "top_holders", "the eviction log names the top holders")
	require.Contains(t, out, big.String(), "the biggest holder's user_id is logged")
	require.Regexp(t, big.String()+`=\d+%`, out, "the biggest holder's share of the budget is logged")
}

// newTestBudget is a windowBudget with an injected limit (no sweeper goroutine). lastReco
// is seeded to now so registerConn does not fire a surprise async recompute during setup;
// tests drive recomputeAndEvict explicitly.
func newTestBudget(limit int64) *windowBudget {
	b := &windowBudget{limit: limit, conns: map[*connWindow]*connTrack{}, relief: make(chan struct{}), evicted: map[uuid.UUID]int64{}, drainingBy: map[uuid.UUID]int64{}, shed: map[*windowChannel]struct{}{}}
	b.invMargin.Store(1 << 62)
	b.lastReco.Store(time.Now().UnixNano())
	return b
}

// A busy session channel driven through the real gateway is visible to the
// process budget. "quiet" is an exec connector that does not read stdin, so the
// client's writes stay unread and the estimate rises.
func TestWindowBudgetSeesFloodedSession(t *testing.T) {
	e := newSSHEnv(t, Config{})
	e.m["rquiet"] = uuid.New()
	p, err := CompilePolicy(testSnapshot(t, e.m, sshPolicies, nil, res{"rquiet", "quiet", "quiet"}))
	require.NoError(t, err)
	e.f.setPolicy(p)

	c, err := e.dial("alice+quiet", e.keys["alice"])
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	ch, reqs, err := c.OpenChannel("session", nil)
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs)
	ok, err := ch.SendRequest("exec", true, gossh.Marshal(struct{ Command string }{"sleep"}))
	require.NoError(t, err)
	require.True(t, ok)

	go func() {
		buf := make([]byte, 8)
		for {
			if _, err := ch.Write(buf); err != nil {
				return
			}
		}
	}()
	require.Eventually(t, func() bool {
		return sshWindow.total() > 8<<20
	}, 30*time.Second, 200*time.Millisecond, "the budget did not see the flooded session channel")
}

// newWindowChannel registers with the budget; Close and the client's answer to it release the
// channel's window. The connection was registerConn'd (authenticated), so closing the
// channel does NOT drop the connection from the budget — it keeps paying its sessionless
// base until deregisterConn (the socket close). Previously removeLocked deleted the track
// on the last channel, so a connection that opened and closed a channel fell out of the
// budget; the expectation is updated to the retained-track behavior.
func TestWindowChannelRegisterRelease(t *testing.T) {
	b := newTestBudget(1 << 30)
	cw := &connWindow{}
	b.registerConn(cw, uuid.Nil) // the connection authenticated
	accepted := make(chan *windowChannel, 1)
	c := sshWindowPair(t, func(ch gossh.Channel) { accepted <- newWindowChannel(ch, cw, b, uuid.Nil) })
	ch, reqs, err := c.OpenChannel("d", nil)
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs)
	wc := <-accepted

	cw.wireIn.Store(10 << 20) // a gap on the registered channel
	require.Positive(t, b.total(), "a registered channel is counted")
	require.NoError(t, wc.Close())
	require.Greater(t, b.total(), int64(windowCapPerChannel/8), "closed, but not answered: still counted")
	wc.over(false)
	cw.wireIn.Store(0) // drop the wire so only the fixed base remains
	require.Equal(t, int64(windowConnXfer+windowConnBase), b.total(), "the connection base remains after the channel closes")

	b.deregisterConn(cw) // the socket closed
	require.Zero(t, b.total(), "the socket close releases the connection")
	_ = ch.Close()
}

// a late register/deregister after the socket close does not resurrect the
// connection's budget entry.
func TestWindowConnTrackNoResurrectionAfterClose(t *testing.T) {
	b := newTestBudget(1 << 30)
	cw := &connWindow{}
	b.registerConn(cw, uuid.Nil)
	b.deregisterConn(cw)
	b.register(cw, &windowChannel{cw: cw}, uuid.Nil) // a late channel on a closed socket
	b.mu.Lock()
	_, ok := b.conns[cw]
	b.mu.Unlock()
	require.False(t, ok, "a register after the socket close does not resurrect the connection")
}

// When the whole budget is full, eviction takes the single biggest holder, closes
// AND drains it (a client that ignores the close still loses the buffer), and leaves an
// honest, actively-drained channel alone. Stuck and sibling sit on SEPARATE connections so
// the stuck channel does not inflate the sibling's shared connection wire (the same-connection
// neighbour accounting is covered by TestWindowChannelNoNeighbourOverpay).
func TestWindowBudgetEvictsBiggestAndDrains(t *testing.T) {
	b := newTestBudget(3 << 20) // tiny limit: one full stuck window (~4 MiB occupancy) exceeds it

	// stuck channel on its own connection: the server does not read it, so the
	// window reaches its cap and the client blocks there.
	cwStuck := &connWindow{}
	stuckCh := make(chan *windowChannel, 1)
	cStuck := sshWindowPairCW(t, cwStuck, func(ch gossh.Channel) {
		stuckCh <- newWindowChannel(ch, cwStuck, b, uuid.Nil) // never read
	})
	stuck, reqs1, err := cStuck.OpenChannel("d", nil)
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs1)
	wcStuck := <-stuckCh
	go func() {
		buf := make([]byte, 32<<10)
		for {
			if _, err := stuck.Write(buf); err != nil {
				return
			}
		}
	}()

	// honest sibling on a separate connection: an active transfer the server drains, so its
	// occupancy stays near zero and it must survive eviction.
	cwSib := &connWindow{}
	sibCh := make(chan *windowChannel, 1)
	cSib := sshWindowPairCW(t, cwSib, func(ch gossh.Channel) {
		wc := newWindowChannel(ch, cwSib, b, uuid.Nil)
		go func() { _, _ = io.Copy(io.Discard, wc) }() // drains
		sibCh <- wc
	})
	sib, reqs2, err := cSib.OpenChannel("d", nil)
	require.NoError(t, err)
	go gossh.DiscardRequests(reqs2)
	wcSib := <-sibCh
	stopSib := make(chan struct{})
	go func() {
		buf := make([]byte, 32<<10)
		for {
			select {
			case <-stopSib:
				return
			default:
			}
			if _, err := sib.Write(buf); err != nil {
				return
			}
		}
	}()
	require.Eventually(t, func() bool { return wcSib.read.Load() > 1<<20 }, 10*time.Second, 50*time.Millisecond, "sibling not draining")

	// Quiesce the honest sibling so its window drains to ~empty; it stays open and is written
	// again below to prove it survived. Under CPU contention an active transfer genuinely holds
	// ~a window in flight, which would make it an eviction candidate; stopping the feed lets its
	// own-connection wire catch up so the stuck channel is the sole over-limit holder.
	close(stopSib)
	require.Eventually(t, func() bool {
		wcSib.maybeResetBlocked() // as the sweeper: the last read may have filled its buffer, the question tells that nothing is left
		return wcSib.occupancy() < 1<<20
	}, 5*time.Second, 2*windowDrainIdle, "sibling did not drain")

	runtime.GC()
	h0 := sshWindowHeap()
	require.Eventually(t, func() bool { return b.total() > b.limit }, 30*time.Second, 100*time.Millisecond, "budget never filled")
	full := sshWindowHeap() - h0

	victims, connV := b.recomputeAndEvict(time.Now())
	b.drainVictims(victims, connV)
	require.Contains(t, victims, wcStuck, "the stuck channel is evicted when the budget is over")
	require.NotContains(t, victims, wcSib, "the honest sibling is not evicted")

	// the honest sibling survives: still usable and still tracked
	_, err = wcSib.Write([]byte("ping"))
	require.NoError(t, err, "the honest sibling channel is still open")

	time.Sleep(1 * time.Second)
	reclaimed := full - (sshWindowHeap() - h0)
	require.Greater(t, reclaimed, int64(2<<20), "the drain must reclaim the stuck buffer (reclaimed %d KiB)", reclaimed>>10)
	require.NoError(t, wcSib.Close())
}

// A stuck channel sharing a connection with a big drained transfer (a 1 GiB scp) is
// NOT charged its neighbour's traffic — occupancy discounts the connection payload other
// channels drained since this channel's baseline, leaving only this channel's own window
// plus a bounded sibling-window allowance. Without the discount it clamps at the cap.
func TestWindowChannelNoNeighbourOverpay(t *testing.T) {
	b := newTestBudget(2 << 30)
	cw := &connWindow{}
	cw.chans.Store(2) // a stuck channel and an scp share this connection
	stuck := &windowChannel{cw: cw}
	scp := &windowChannel{cw: cw}
	b.register(cw, stuck, uuid.Nil)
	b.register(cw, scp, uuid.Nil)
	stuck.resetBaseline() // connRead0=0, others0=1, baseline=0: it holds nothing yet

	// the scp streams 1 GiB through ITS channel: the connection's wire and read both climb
	cw.wireIn.Store(1 << 30)
	cw.payloadRead.Store(1 << 30)

	allowance := int64(2*windowChannelWindowSize) * windowKNum / windowKDen // own + one sibling window
	require.Less(t, stuck.occupancy(), allowance,
		"a stuck channel is not charged its neighbour's 1 GiB of drained traffic")
}

// Undercount direction: the neighbour discount must NOT drop a stuck channel below its
// OWN window. A sibling draining wire that arrived BEFORE the stuck channel's baseline is the
// case the one-window allowance (others0×window) protects: that pre-baseline wire is not in the
// stuck channel's gap, so discounting the sibling's full drained payload would erase the stuck
// channel's own window. This is the mirror of NoNeighbourOverpay: the discount bounds from above,
// never below the real buffer held. It is red if the others0 allowance is removed.
func TestWindowChannelStuckStillChargedWhileNeighbourDrains(t *testing.T) {
	b := newTestBudget(2 << 30)
	cw := &connWindow{}
	cw.chans.Store(2) // a stuck channel and a draining scp share this connection
	stuck := &windowChannel{cw: cw}
	scp := &windowChannel{cw: cw}
	b.register(cw, stuck, uuid.Nil)
	b.register(cw, scp, uuid.Nil)

	// before the stuck channel's baseline the scp already holds one full window on the connection
	// wire (received, not yet drained).
	cw.wireIn.Store(windowChannelWindowSize)
	stuck.resetBaseline() // baseline=one window, connRead0=0, others0=1, read=0

	// now the stuck channel floods its OWN full window and the scp drains its pre-baseline window.
	cw.wireIn.Add(windowChannelWindowSize)        // the stuck channel's own window arrives
	cw.payloadRead.Store(windowChannelWindowSize) // the scp drains its pre-baseline window

	require.GreaterOrEqual(t, stuck.occupancy(), int64(windowChannelWindowSize),
		"the neighbour discount must not erase the stuck channel's own window when a sibling drains pre-baseline wire")
}

// A packet is read and counted BEFORE the throttle blocks the return, so the bytes wait
// in the transport buffer, never in a channel window — the overshoot is one packet per
// connection whatever the reader count. The old gate() ran before Read, so a blocked reader
// had not yet counted (or read) its packet; this guards that regression.
func TestWindowReadReadsBeforeBlocking(t *testing.T) {
	b := newTestBudget(10 << 20)
	b.pinned.Store(100 << 20) // T over the ceiling, so Λ > limit×1.25: admit is false
	b.recomputing.Store(true) // block the self-relieving forced recompute so the throttle holds
	cw := &connWindow{budget: b}
	a, bp := net.Pipe()
	t.Cleanup(func() { _ = a.Close(); _ = bp.Close() })
	wc := windowConn{Conn: bp, cw: cw}
	go func() { _, _ = a.Write(make([]byte, 1000)) }()
	done := make(chan int, 1)
	go func() { n, _ := wc.Read(make([]byte, 1000)); done <- n }()

	require.Eventually(t, func() bool { return cw.wireIn.Load() == 1000 }, 2*time.Second, 2*time.Millisecond,
		"the packet is read and counted before the throttle blocks the return")
	select {
	case <-done:
		t.Fatal("Read handed the packet upstream while the budget was over the ceiling")
	case <-time.After(50 * time.Millisecond):
	}
	b.pinned.Store(0)
	b.recomputing.Store(false)
	b.broadcastRelief()
	select {
	case n := <-done:
		require.Equal(t, 1000, n)
	case <-time.After(windowGateMaxWait + time.Second):
		t.Fatal("Read never resumed after relief")
	}
}

// Honest traffic is not starved by a flood: the live counter Λ subtracts the payload relayed
// out, so raw input that is fully drained does NOT keep the budget over the ceiling. The old
// scheme counted only input, so an honest scp ate its own headroom (the 0.4 MB/s starvation).
// This replaces the old per-connection exception: there is now no per-connection floor, every
// over-ceiling reader waits, and an honest stream flows only because its reads lower Λ.
func TestWindowLiveCounterSubtractsReads(t *testing.T) {
	b := newTestBudget(10 << 20)
	b.wireSince.Store(100 << 20) // a lot of input arrived since the last recompute
	require.False(t, b.admit(), "raw input alone over the ceiling blocks")
	require.Greater(t, b.live(), b.limit, "Λ counts the undrained input")

	b.payloadReadSince.Store(100 << 20) // ...but it was all relayed out to the target (drained)
	require.True(t, b.admit(), "a fully drained flood is admitted: Λ subtracts the reads")
	require.LessOrEqual(t, b.live(), int64(0), "Λ returns to ~0 when input equals payload read")
}

// Per-person headroom: when Λ sits in the 0.25× band between the hot ceiling (1.25×) and the
// other ceiling (1.5×), a connection whose owner is HOT is throttled but a connection whose owner
// is NOT hot flows — the band is the headroom the flooder's stop reserves for honest owners.
func TestWindowPersonHotHeadroom(t *testing.T) {
	b := newTestBudget(10 << 20)
	require.Equal(t, b.limit*125/100, b.hotCeil())
	require.Equal(t, b.limit*150/100, b.otherCeil())
	b.recomputing.Store(true)           // block the self-relieving recompute so a throttle would hold
	b.pinned.Store(b.limit * 140 / 100) // Λ = 1.4× limit: above the hot ceiling, below the other ceiling

	read := func(hot bool) <-chan int {
		cw := &connWindow{budget: b}
		cw.personHot.Store(hot)
		a, bp := net.Pipe()
		t.Cleanup(func() { _ = a.Close(); _ = bp.Close() })
		wc := windowConn{Conn: bp, cw: cw}
		go func() { _, _ = a.Write(make([]byte, 100)) }()
		done := make(chan int, 1)
		go func() { n, _ := wc.Read(make([]byte, 100)); done <- n }()
		return done
	}

	select { // a non-hot owner flows inside the headroom reserved for it
	case n := <-read(false):
		require.Equal(t, 100, n, "a non-hot connection flows in the 0.25 headroom band")
	case <-time.After(2 * time.Second):
		t.Fatal("a non-hot connection was throttled inside its reserved headroom")
	}
	select { // a hot owner is throttled in the same band
	case <-read(true):
		t.Fatal("a hot connection was not throttled above the 1.25× ceiling")
	case <-time.After(200 * time.Millisecond):
	}
}

// The per-person eviction tally attributes each shed holder to its owner, so a diagnosis can tell
// whether an honest user lost anything. A hot person over the budget is shed; the honest person is
// not, and the tally reflects exactly that.
func TestWindowEvictedTally(t *testing.T) {
	hot, other := uuid.New(), uuid.New()
	b := newTestBudget(40 << 20) // threshold = 10 MiB
	mk := func(p uuid.UUID, wire int64) {
		cw := &connWindow{}
		cw.wireIn.Store(wire)
		cw.lastPerson = p // a prior recompute recorded the owner (set before this eviction pass)
		b.register(cw, &windowChannel{cw: cw}, p)
	}
	for i := 0; i < 6; i++ {
		mk(hot, 5<<20) // the hot person: aggregate well over the threshold
	}
	mk(other, 1<<20) // the honest person: small, never hot
	require.Greater(t, b.total(), b.limit, "the budget is over its limit")

	chV, connV := b.recomputeAndEvict(time.Now())
	b.drainVictims(chV, connV)
	require.Greater(t, b.evictedOf(hot), int64(0), "the hot person's holders are counted as evicted")
	require.Equal(t, int64(0), b.evictedOf(other), "the honest person is never evicted")
}

// Eviction order: STUCK channels (buffer not empty within windowTick) are shed before LIVE
// ones (an honest transfer the client is still draining). Reproduces Bob's break: eight
// sub-threshold attackers (stuck, no person hot) beside Bob's single LIVE stream that is the
// BIGGEST holder. Score-only ranking shed the biggest first — Bob — even though the stuck
// attackers alone could reach the low-water mark. With the stuck-before-live key Bob survives.
func TestWindowEvictionPrefersStuckOverLiveBurst(t *testing.T) {
	b := newTestBudget(80 << 20) // threshold = 20 MiB, so no single person is hot
	attackers := map[*windowChannel]bool{}
	mk := func(p uuid.UUID, wire int64, live bool) *windowChannel {
		cw := &connWindow{}
		cw.wireIn.Store(wire)
		cw.lastPerson = p
		ch := &windowChannel{cw: cw}
		if live {
			ch.lastEmpty.Store(time.Now().UnixNano()) // emptied just now: LIVE
		} // else lastEmpty stays 0: STUCK
		b.register(cw, ch, p)
		return ch
	}
	for i := 0; i < 8; i++ {
		attackers[mk(uuid.New(), 5<<20, false)] = true // each ~8 MiB, a distinct sub-threshold person, STUCK
	}
	bob := mk(uuid.New(), 11<<20, true) // ~17.6 MiB: the BIGGEST holder, LIVE, still under threshold
	require.Greater(t, bob.occupancy(), int64(16<<20), "Bob is the single biggest holder")
	require.Greater(t, b.total(), b.limit, "the budget is over its limit")

	chV, connV := b.recomputeAndEvict(time.Now())
	b.drainVictims(chV, connV)
	require.NotEmpty(t, chV, "eviction fired")
	for _, v := range chV {
		require.True(t, attackers[v], "only the stuck attackers are shed, never Bob's live stream")
	}
	require.LessOrEqual(t, b.total(), b.limit*windowLowNum/windowLowDen, "stopped at the low-water mark")
}

// Eviction order: LIVE channels are NOT protected — when the STUCK channels do not free
// enough to reach the low-water mark, a live channel is shed too. One small stuck channel
// beside one large live stream, both over the limit together: the stuck shed alone leaves
// the budget over, so the live stream is shed next and the mark is reached.
func TestWindowEvictionShedsLiveWhenStuckInsufficient(t *testing.T) {
	b := newTestBudget(20 << 20)
	mk := func(wire int64, live bool) *windowChannel {
		cw := &connWindow{}
		cw.wireIn.Store(wire)
		ch := &windowChannel{cw: cw}
		if live {
			ch.lastEmpty.Store(time.Now().UnixNano())
		}
		b.register(cw, ch, uuid.Nil)
		return ch
	}
	mk(2500<<10, false)      // ~4 MiB, STUCK
	live := mk(20<<20, true) // ~32 MiB, LIVE
	require.Greater(t, b.total(), b.limit, "the budget is over its limit")

	chV, connV := b.recomputeAndEvict(time.Now())
	b.drainVictims(chV, connV)
	require.Contains(t, chV, live, "the live channel is shed when the stuck channel is not enough")
	require.LessOrEqual(t, b.total(), b.limit*windowLowNum/windowLowDen, "reached the low-water mark")
}

// the per-person aggregation (hotLocked) sums EXACTLY to the live estimate of every connection
// + all draining memory. This is what guarantees that, with the budget over its limit and few
// people, someone always exceeds a quarter — so the hot filter engages and an honest holder is
// never swept up by the global fallback. Draining must be attributed per person (drainingBy)
// for the equality to hold.
func TestWindowPerPersonSumsToTotal(t *testing.T) {
	alice, bob := uuid.New(), uuid.New()
	b := newTestBudget(40 << 20)
	mk := func(p uuid.UUID, wire int64) {
		cw := &connWindow{}
		cw.wireIn.Store(wire)
		b.register(cw, &windowChannel{cw: cw}, p)
	}
	mk(alice, 5<<20)
	mk(bob, 3<<20)
	b.draining.Store(50 << 20) // alice's prior eviction still draining
	b.drainingBy[alice] = 50 << 20
	b.mu.Lock()
	perPerson, _, _ := b.hotLocked()
	var sum int64
	for _, v := range perPerson {
		sum += v
	}
	total := b.totalLocked() + b.draining.Load()
	b.mu.Unlock()
	require.Equal(t, total, sum, "per-person sum must equal the estimate + draining")
}

// after alice's channels are mass-evicted their memory is still draining. When live input is
// over the limit again, the next pass must keep alice HOT (through drainingBy) so the honest
// streams beside her are not swept up by the global fallback. Proven red by dropping the
// drainingBy term from hotLocked (then anyHot=false and an honest stream is evicted).
func TestWindowDrainingKeepsAttackerHotBobSurvives(t *testing.T) {
	alice := uuid.New()
	b := newTestBudget(40 << 20) // quarter = 10 MiB
	stream := func(p uuid.UUID, wire int64) *windowChannel {
		cw := &connWindow{}
		cw.wireIn.Store(wire)
		ch := &windowChannel{cw: cw}
		ch.lastEmpty.Store(time.Now().UnixNano()) // LIVE
		b.register(cw, ch, p)
		return ch
	}
	for range 5 {
		stream(uuid.New(), 5<<20) // ~8 MiB live honest stream, under a quarter
	}
	hers := stream(alice, 3<<20) // alice's few remaining live channels, also under a quarter on their own
	b.draining.Store(100 << 20)  // alice's mass-evicted channels, still draining (well over a quarter)
	b.drainingBy[alice] = 100 << 20
	require.Greater(t, b.total(), b.limit, "the budget is over its limit without draining")

	chV, connV := b.recomputeAndEvict(time.Now())
	require.Equal(t, []*windowChannel{hers}, chV, "no honest stream is evicted while alice drains")
	for _, cw := range connV {
		require.Same(t, hers.cw, cw)
	}
}

// checks the computed memory ratio holds with the current library version.
func TestWindowCapHeapWithinKOfWire(t *testing.T) {
	sizes := []int{windowMaxPacketPayload}
	if os.Getenv("WINDOWHEAP") != "" { // the small ones take long: on a load host
		sizes = append(sizes, 1, 2, 8)
	}
	for _, s := range sizes {
		n := (int64(windowChannelWindowSize) - 64<<10) / int64(s) // just under one window, so the client never blocks
		if n < 1 {
			n = 1
		}
		cw := &connWindow{}
		c := sshWindowPairCW(t, cw, func(gossh.Channel) {})
		ch, reqs, err := c.OpenChannel("x", nil)
		require.NoError(t, err)
		go gossh.DiscardRequests(reqs)
		runtime.GC()
		h0 := sshWindowHeap()
		buf := make([]byte, s)
		for i := int64(0); i < n; i++ {
			if _, err := ch.Write(buf); err != nil {
				break
			}
		}
		time.Sleep(500 * time.Millisecond) // let the server finish buffering
		heap := sshWindowHeap() - h0
		wire := cw.wireIn.Load()
		require.Positive(t, wire)
		t.Logf("packet=%d B: heap=%d KiB wire=%d KiB ratio=%.2f", s, heap>>10, wire>>10, float64(heap)/float64(wire))
		require.Greater(t, heap, n*int64(s)/2, "positive control: the window is full")
		require.LessOrEqual(t, heap*windowKDen, wire*windowKNum, "packet=%d B: heap/wire exceeds k", s)
		_ = c.Close()
	}
}
