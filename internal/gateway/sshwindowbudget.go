package gateway

import (
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// windowBudget accounting half: tracking, estimate and totals. Constants are
// in sshwindowconst.go, the limit is in memory.go; eviction, the sweeper and metrics in sshwindoweviction.go.

// connTrack is the budget's view of one connection: its channels, the owner (for
// per-person aggregation), when it was first registered and a monotonic sequence — the
// last two are the deterministic eviction tie-break (oldest connection first, then lowest
// sequence), never a grace.
type connTrack struct {
	channels map[*windowChannel]struct{}
	cw       *connWindow // the connection this track belongs to (its wire counter)
	person   uuid.UUID
	start    time.Time
	seq      uint64
	open     bool // registerConn ran (the socket is up): keep the track through channel churn
}

// windowBudget bounds the unread-window memory of all SSH connections together.
type windowBudget struct {
	limit int64

	pinned           atomic.Int64 // T: memory measured held after the last recompute, INCLUDING bytes still draining
	draining         atomic.Int64 // occupancy of evicted channels not yet drained/closed (memory still held)
	wireSince        atomic.Int64 // input (wire bytes read) across all connections since the last recompute
	payloadReadSince atomic.Int64 // payload relayed out (channel reads + drained extended data) since the last recompute
	recomputing      atomic.Bool  // a recompute is already running (single-flight)
	lastReco         atomic.Int64 // UnixNano of the last recompute; rate-limits the non-forced read-path trigger

	invMargin atomic.Int64 // min(Λ before reset − measured T) across recomputes; must stay ≥ 0 (Λ never undercounts T)

	gauge    atomic.Pointer[metrics.Gauge]   // werbot_gateway_ssh_window_bytes; nil until attached
	refusedC atomic.Pointer[metrics.Counter] // werbot_gateway_ssh_window_refused_total
	logger   atomic.Pointer[slog.Logger]

	reliefMu sync.Mutex
	relief   chan struct{} // closed (and replaced) when eviction brings the budget under the limit

	mu         sync.Mutex
	conns      map[*connWindow]*connTrack
	lastLog    time.Time                    // under mu: last time the "budget full" log fired
	evicted    map[uuid.UUID]int64          // under mu: per-person eviction tally (diagnosis; nil disables)
	drainingBy map[uuid.UUID]int64          // under mu: per-person share of b.draining (evicted memory not yet freed); keeps the hot aggregation complete
	shed       map[*windowChannel]struct{}  // under mu: evicted channels whose memory is not freed yet
	stalls     map[*connWindow]*windowStall // under mu: their connections (stalledLocked)
}

// evictedOf reports how many of person's holders eviction has shed (diagnosis for the honest-break
// investigation). Returns 0 when the tally is disabled.
func (b *windowBudget) evictedOf(person uuid.UUID) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.evicted == nil {
		return 0
	}
	return b.evicted[person]
}

func newWindowBudget() *windowBudget {
	limit, _ := MemoryShares(debug.SetMemoryLimit(-1))
	b := &windowBudget{limit: limit, conns: map[*connWindow]*connTrack{}, relief: make(chan struct{}), evicted: map[uuid.UUID]int64{}, drainingBy: map[uuid.UUID]int64{}, shed: map[*windowChannel]struct{}{}}
	b.invMargin.Store(1 << 62) // starts high; each recompute lowers it to the min Λ−T margin seen
	return b
}

// chargeShedLocked charges ch, an evicted channel, with bytes to the total and to its owner,
// both under b.mu so that they move together (hotLocked). Caller holds b.mu.
func (b *windowBudget) chargeShedLocked(ch *windowChannel, bytes int64) {
	d := bytes - ch.drainBytes
	ch.drainBytes = bytes
	ch.cw.shed += d
	b.draining.Add(d)
	if b.drainingBy[ch.drainPerson] += d; b.drainingBy[ch.drainPerson] <= 0 {
		delete(b.drainingBy, ch.drainPerson)
	}
}

// measureShedLocked charges the shed channels. Each sees all input of its connection since it
// was last empty, so their sum would count the same input many times. Caller holds b.mu.
func (b *windowBudget) measureShedLocked() {
	left := map[*connWindow]int64{}
	for ch := range b.shed {
		if _, seen := left[ch.cw]; !seen {
			left[ch.cw] = ch.cw.unread() * windowKNum / windowKDen
		}
		n := min(ch.occupancy(), left[ch.cw])
		left[ch.cw] -= n
		b.chargeShedLocked(ch, n)
	}
}

// releaseDrain takes ch, an evicted channel that is drained, out of the accounting. Takes
// b.mu briefly.
func (b *windowBudget) releaseDrain(ch *windowChannel) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.chargeShedLocked(ch, 0)
	delete(b.shed, ch)
}

// attachMetrics wires the budget's gauge, eviction counter and logger to m once the front
// has a registry; nil m (a private test registry) attaches nothing. The metric handles
// are idempotent by name, so several fronts on one registry share them. Safe to call
// concurrently with the sweeper, which reads the handles atomically.
func (b *windowBudget) attachMetrics(m *metrics.Registry, log *slog.Logger) {
	if m != nil {
		b.gauge.Store(m.Gauge("werbot_gateway_ssh_window_bytes", "Estimated unread SSH channel-window memory charged across all connections."))
		b.refusedC.Store(m.Counter("werbot_gateway_ssh_window_refused_total", "SSH holders evicted because the window budget was full."))
	}
	if log != nil {
		b.logger.Store(log)
	}
}

// trackLocked returns cw's connTrack, creating it on first use; a non-nil person is
// recorded (the authenticated owner), nil never overwrites a known one. A connection whose
// socket already closed (deregisterConn ran) is NOT resurrected: it returns nil. Caller
// holds b.mu.
func (b *windowBudget) trackLocked(cw *connWindow, person uuid.UUID) *connTrack {
	if cw.closed.Load() {
		return nil
	}
	t := b.conns[cw]
	if t == nil {
		t = &connTrack{channels: map[*windowChannel]struct{}{}, cw: cw, person: person, start: time.Now(), seq: windowSeq.Add(1)}
		b.conns[cw] = t
		return t
	}
	if person != uuid.Nil {
		t.person = person
	}
	return t
}

// registerConn tracks an authenticated connection even before it opens any channel, so a
// sessionless connection is charged its base cost and can be evicted when the budget is
// full. Called once per connection at a successful handshake. The track is kept through
// channel churn until deregisterConn (the socket close).
func (b *windowBudget) registerConn(cw *connWindow, person uuid.UUID) {
	if cw == nil {
		return
	}
	b.mu.Lock()
	if t := b.trackLocked(cw, person); t != nil {
		t.open = true
	}
	b.mu.Unlock()
	// A flood of idle sessionless connections sends no data, so the read path never fires;
	// schedule a (rate-limited, single-flighted) recompute so such a burst is bounded within
	// windowRecomputeMinInterval instead of waiting for the 1 s sweeper.
	if time.Since(time.Unix(0, b.lastReco.Load())) >= windowRecomputeMinInterval {
		b.triggerEvict()
	}
}

// register records channel ch of connection cw owned by person.
func (b *windowBudget) register(cw *connWindow, ch *windowChannel, person uuid.UUID) {
	if cw == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if t := b.trackLocked(cw, person); t != nil {
		t.channels[ch] = struct{}{}
	}
}

// deregister drops ch. The connection track is kept while its socket is still open (open),
// so a connection that opens and closes channels keeps paying its base; a track that was
// never registerConn'd is forgotten once its last channel is gone.
func (b *windowBudget) deregister(cw *connWindow, ch *windowChannel) {
	if cw == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.removeLocked(ch)
}

// deregisterConn forgets the whole connection (and all its channels) when its socket
// closes, and tombstones it so a late register cannot resurrect the entry.
func (b *windowBudget) deregisterConn(cw *connWindow) {
	if cw == nil {
		return
	}
	cw.closed.Store(true)
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.conns, cw)
}

// estimate is the charged memory of one connection: the occupancy of every channel
// (charged from the moment it opened, no grace), plus base cost ONLY for the unbounded
// abuse — a channel WITHOUT a session slot, and a connection WITHOUT any session. Slotted
// sessions are bounded by MaxSessions, so charging them base would wrongly close
// thousands of honest idle sessions. On top comes what its ended channels hold. evictToLowWaterLocked ranks by the same occupancy, so
// the eviction target and the stop condition share one basis. Caller holds b.mu.
func (b *windowBudget) estimate(t *connTrack) int64 {
	sum := int64(windowConnXfer) // per-connection transport overhead x/crypto holds beyond the occupancy estimate (see the const)
	for ch := range t.channels {
		sum += ch.base()
	}
	sum += t.held() + t.cw.ended.Load()
	if !hasSession(t) {
		// The sessionless base is the measured idle cost plus the transport/bufio bytes the
		// connection has pulled off the wire beyond its channel windows, capped.
		sum += windowConnBase + connWire(t.cw)
	}
	return sum
}

// connWire is the capped per-connection wire term of the sessionless base.
func connWire(cw *connWindow) int64 {
	if cw == nil {
		return 0
	}
	if w := cw.wireIn.Load(); w < windowConnWireCap {
		return w
	}
	return windowConnWireCap
}

// hasSession reports whether the connection holds a session slot (bounded by MaxSessions):
// such a connection never pays the per-connection base and is never evicted whole — only
// its flooding channel is shed, so the session survives.
func hasSession(t *connTrack) bool {
	for ch := range t.channels {
		if ch.slotted.Load() {
			return true
		}
	}
	return false
}

// total is the charged memory of every connection together.
func (b *windowBudget) total() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totalLocked()
}

func (b *windowBudget) totalLocked() int64 {
	var sum int64
	for _, t := range b.conns {
		sum += b.estimate(t)
	}
	return sum
}

// removeLocked drops ch from its connection's set. The track is kept while the socket is
// open (open), so an open+close of a channel does not drop the connection from the budget;
// a track never registerConn'd is forgotten once empty. Called with b.mu held.
func (b *windowBudget) removeLocked(ch *windowChannel) {
	t := b.conns[ch.cw]
	if t == nil {
		return
	}
	delete(t.channels, ch)
	if len(t.channels) == 0 && !t.open {
		delete(b.conns, ch.cw)
	}
}
