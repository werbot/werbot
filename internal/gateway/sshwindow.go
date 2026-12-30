package gateway

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"
)

// connWindow holds the byte counters of one SSH connection. wireIn is the bytes read
// off the socket. Each counter takes one atomic add per Read, never per byte, so the
// read path stays cheap.
type connWindow struct {
	wireIn      atomic.Int64
	written     atomic.Int64   // bytes of the writes to the socket that returned
	payloadRead atomic.Int64   // total payload the gateway read on this connection
	dropped     atomic.Int64   // total extended data of its client, which nobody gets
	overhead    atomic.Int64   // framing and control messages up to the last time that all its channels were empty
	shed        int64          // what its shed channels are charged with, under b.mu
	ended       atomic.Int64   // what the channels hold whose close its client has not answered (chargeEnded)
	chans       atomic.Int64   // channel opens in flight on this connection, counted from arrival by guardChannel and by takeForwarded (the per-connection cap)
	forwarded   atomic.Int64   // of chans: connections to remote forwards
	refusals    rate.Sometimes // limits the log of refused connections to remote forwards
	closed      atomic.Bool    // the socket closed (deregisterConn ran): no track resurrection
	conn        io.Closer      // the socket, closed as the eviction fallback
	h           *sshHandler    // of its front: the log and the counter of recoverConn; nil in tests
	budget      *windowBudget  // the budget this connection reports to; nil in tests
	personHot   atomic.Bool    // at the last recompute this connection's owner held > a quarter of the budget: its reads wait at the lower (1.25×) ceiling, others at 1.5×
	lastPerson  uuid.UUID      // the owner recorded at the last recompute, under b.mu; used for the per-person eviction tally
}

// connWindowKey holds the *connWindow of a connection.
type connWindowKey struct{}

// connWindowOf is the connWindow of the connection of ctx, nil if none.
func connWindowOf(ctx ssh.Context) *connWindow {
	cw, _ := ctx.Value(connWindowKey{}).(*connWindow)
	return cw
}

// personOf is the authenticated user's ID, used to aggregate the budget per person;
// uuid.Nil when the control plane was unreachable and no user was found.
func personOf(ctx ssh.Context) uuid.UUID {
	if u := handshakeUser(ctx); u != nil {
		return u.ID
	}
	return uuid.Nil
}

// windowSeq numbers channels in creation order; eviction uses it as a
// deterministic final tie-break so eviction never depends on Go's map order.
var windowSeq atomic.Uint64

// windowConn wraps a net.Conn to count the bytes read off the wire and to throttle
// the read when the whole budget is over its limit.
type windowConn struct {
	net.Conn
	cw *connWindow
}

// Read is the memory-growing path: it buffers more client data into the SSH channel
// windows. It reads one packet, counts it, then gate blocks the RETURN while the budget is
// over the ceiling. The bytes already read sit in p (the caller's transport buffer, one
// packet), not yet dispatched into any channel window, so blocking before returning caps
// the in-flight overshoot at one packet per connection whatever the reader count — the
// window memory itself never climbs past the ceiling because x/crypto cannot process this
// packet into a channel until Read returns.
func (c windowConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.cw.wireIn.Add(int64(n))
		if c.cw.budget != nil {
			c.cw.budget.wireSince.Add(int64(n)) // feed the recompute-cadence counter
		}
	}
	c.cw.gate()
	return n, err
}

// Close forgets the connection from the budget, then closes the socket. It runs on every
// connection teardown: the wrappers (handshakeConn, the idle timer) close through to here.
func (c windowConn) Close() error {
	if c.cw != nil && c.cw.budget != nil {
		c.cw.budget.deregisterConn(c.cw)
	}
	return c.Conn.Close()
}

// gate is the post-read throttle, called after a packet is read and counted but before Read
// returns it to x/crypto. The fast path is a few atomic loads. A cadence recompute is
// scheduled (never blocking, rate-limited) when enough new input has arrived. When the live
// counter Λ is over the ceiling (limit×1.25) the transport read loop blocks until the next
// recompute measures the real remainder and evicts the biggest holders; a drained flood keeps Λ
// low (reads subtract) and never blocks. The eviction runs on its own goroutine (closing or
// draining a channel of this same connection from the read loop would reenter the SSH stack and
// deadlock).
//
// The HARD memory bound is held by EVICTION, not by this throttle. The throttle only slows the
// read loops while Λ is over, to buy the recompute+eviction time; it advises, it does not bound.
// The ceiling is per PERSON: a connection whose owner was HOT at the last recompute (held more
// than a quarter of the budget) waits once Λ passes 1.25× the limit; every other connection waits
// only past 1.5×. So a flooder (hot) is stopped at 1.25× and the 0.25× headroom is left for honest
// owners — an honest stream barely needs it, since its reads keep Λ low. The headroom is a fixed
// 0.25× of the budget whatever the connection count (not a per-connection floor, which N accounts
// could multiply into a hole), so the whole budget is bounded by 1.5× the limit at any speed.
func (cw *connWindow) gate() {
	b := cw.budget
	if b == nil {
		return
	}
	if b.wireSince.Load() > windowRecomputeDelta &&
		time.Since(time.Unix(0, b.lastReco.Load())) >= windowRecomputeMinInterval {
		b.triggerEvict()
	}
	ceil := b.otherCeil()
	if cw.personHot.Load() {
		ceil = b.hotCeil()
	}
	if b.live() > ceil {
		b.throttle(ceil)
	}
}

// windowChannel wraps an accepted channel. It drains the client's extended data (the
// gateway only ever writes a channel's Stderr, so nothing is lost), counts the payload
// the gateway reads, and keeps the emptiness state: a per-channel baseline of
// the connection's wireIn taken whenever the channel's buffer is seen empty, so
// occupancy is measured only since the last emptiness and the cumulative per-packet
// framing of a drained channel never accrues.
type windowChannel struct {
	gossh.Channel
	cw      *connWindow
	budget  *windowBudget
	reading sync.Mutex   // held for a Read: at the end x/crypto wakes one that waits, not the others
	seq     uint64       // creation order, the deterministic eviction tie-break
	read    atomic.Int64 // total payload this channel read
	slotted atomic.Bool  // the channel holds a session slot (bounded by MaxSessions): no base cost

	baseline       atomic.Int64  // cw.wireIn at the last time this channel was empty
	connRead0      atomic.Int64  // cw.payloadRead at the last emptiness: neighbours' drained bytes are measured from here
	others0        atomic.Int64  // other open channels on this connection at the last emptiness
	readSinceEmpty atomic.Int64  // payload this channel read since the last emptiness
	readSeq        atomic.Uint64 // bumped before each underlying Read
	lastTickSeq    atomic.Uint64 // readSeq seen at the previous sweeper tick
	inRead         atomic.Bool   // a Read is in progress (blocked when the seq does not move)
	mark           windowMark    // of an earlier Read, under reading
	asking         atomic.Bool   // resetIfEmpty runs
	ending         sync.Mutex    // CloseWrite or writeNothing runs
	lastEmpty      atomic.Int64  // UnixNano of the last time the buffer was seen empty (resetBaseline); eviction prefers STUCK channels (not empty within windowTick) over LIVE ones

	// for leave (sshwindowhold.go); set before the channel is used
	uncount func()                    // out of cw.chans; nil: it is not in it
	client  atomic.Pointer[sshClient] // of the session, held in idle; a pass may shed the channel before it is set
	idle    atomic.Pointer[connIdle]  // nil in tests; as client
	closed  atomic.Bool               // Close was called
	ended   atomic.Bool               // x/crypto ended the channel
	left    atomic.Bool               // leave ran
	shed    atomic.Bool               // the discard takes the rest of the input, set before it reads
	spent   atomic.Bool               // the session is over: nobody needs the input
	origin  atomic.Value              // of a connection to a remote forward: its address at the target
	answer  *time.Timer               // from the close to the end of windowAnswerGrace; under idle.mu
	late    bool                      // counted in idle.late; under idle.mu
	charge  atomic.Int64              // of cw.ended (chargeEnded)

	drainBytes  int64     // occupancy charged to b.draining since the eviction, measured by every pass until it is drained (under b.mu)
	drainPerson uuid.UUID // the owner at eviction, whom drainBytes are charged to
}

// windowDrainSink discards the client's extended data and counts it as payload relayed out, so
// the live counter Λ does not treat drained stderr as still held.
type windowDrainSink struct {
	b  *windowBudget
	cw *connWindow
}

func (s windowDrainSink) Write(p []byte) (int, error) {
	s.cw.dropped.Add(int64(len(p)))
	s.b.payloadReadSince.Add(int64(len(p)))
	return len(p), nil
}

// newWindowChannel wraps ch, registers it with budget b (nil skips the budget) under
// person's aggregate, and starts draining its extended data; the drain ends when the
// channel closes. The baseline starts at the connection's current wireIn, so a channel
// is charged only for what arrives after it opened — there is no grace.
func newWindowChannel(ch gossh.Channel, cw *connWindow, b *windowBudget, person uuid.UUID) *windowChannel {
	wc := &windowChannel{Channel: ch, cw: cw, budget: b, seq: windowSeq.Add(1)}
	if cw != nil {
		wc.startBaseline()
	}
	if ch != nil {
		var sink io.Writer
		if b != nil {
			sink = windowDrainSink{b, cw} // Λ: drained extended data counts as payload relayed out
		} else {
			sink = io.Discard
		}
		go func() { _, _ = io.CopyBuffer(sink, ch.Stderr(), make([]byte, smallRead)) }() // one waits in every channel
	}
	if b != nil {
		b.register(cw, wc, person)
	}
	return wc
}

// Read is the Read of the session. What the session got when the channel is shed is a start of
// the input without a gap: from then on it gets an error, never the end of the input, and a Read
// that already waited drops what it brings.
func (c *windowChannel) Read(p []byte) (int, error) {
	n, err := c.take(p)
	if c.shed.Load() {
		c.client.Load().cut() // before the error can end the session for another reason
		return 0, causeOverflow
	}
	return n, err
}

// take counts the payload read and resets the baseline when the buffer empties:
// buffer.Read returns short (n < len(p)) exactly when it drained the buffer, so a short
// read means the channel is now empty and nothing is unread. A shed channel has two readers,
// its session and the discard; one at a time reads, and the state below is that of its read.
func (c *windowChannel) take(p []byte) (int, error) {
	c.reading.Lock()
	defer c.reading.Unlock()
	c.readSeq.Add(1)
	c.inRead.Store(true)
	n, err := c.Channel.Read(p)
	c.inRead.Store(false)
	if n > 0 {
		c.read.Add(int64(n))
		if !c.left.Load() { // else it is out of chans, and a new channel would take it for its own input that a neighbour read
			c.cw.payloadRead.Add(int64(n))
		}
		c.readSinceEmpty.Add(int64(n))
		if c.budget != nil {
			c.budget.payloadReadSince.Add(int64(n)) // Λ: payload relayed out lowers the live counter
		}
	}
	if n < len(p) { // the read drained the buffer: the channel is empty
		c.resetBaseline()
	}
	c.moveBaseline()
	return n, err
}

// resetBaseline marks the channel empty now: occupancy is measured from here on. It also
// snapshots the connection's read total and the count of sibling channels, so occupancy can
// discount the wire that neighbours (a big scp sharing the connection) drained after this
// point without charging it to this channel.
func (c *windowChannel) resetBaseline() {
	c.startBaseline()
	c.lastEmpty.Store(time.Now().UnixNano())
}

// startBaseline is resetBaseline without the time, for a channel that was never read.
func (c *windowChannel) startBaseline() {
	c.readSinceEmpty.Store(0)
	others := c.cw.chans.Load() - 1 // this channel is counted in chans
	if others < 0 {
		others = 0
	}
	c.others0.Store(others)
	wire := c.cw.wireIn.Load() // before the reads: what is read meanwhile is not taken off later
	c.connRead0.Store(c.cw.payloadRead.Load())
	c.baseline.Store(wire)
}

// isStuck reports whether the buffer has NOT been empty within the last windowTick and the time a
// proof takes (an idle channel gets one with each tick, resetIfEmpty): the
// relay has been held downstream (target.Write blocked) and the channel is accruing memory.
// Eviction prefers stuck channels over LIVE ones (emptied recently), so a transient honest
// burst is not shed before a genuinely jammed channel. A channel never emptied (lastEmpty
// zero) reads as stuck. now comes from the caller so one recompute classifies consistently.
func (c *windowChannel) isStuck(now time.Time) bool {
	return now.Sub(time.Unix(0, c.lastEmpty.Load())) > windowTick+4*windowDrainIdle
}

// occupancy is the charged unread memory of the channel: k*(wire received since the last
// emptiness, minus what was read since and the framing of the read packets), clamped to
// the measured per-channel worst case. Drift-free because the baseline resets on
// emptiness, and the framing subtraction removes the per-packet overhead of already-read
// packets so a large honest transfer does not over-count. A channel whose session is over
// is never read again, so its baseline stays: it is charged for framing and control messages
// of its connection too, and for up to a window of each channel open beside it.
func (c *windowChannel) occupancy() int64 {
	read := c.readSinceEmpty.Load()
	// Neighbours' drained traffic: wire on this connection a SIBLING channel pulled off since
	// this channel's baseline is not in this channel's window and must not be charged to it
	// (a stuck channel beside a 1 GB scp would otherwise accrue to the cap). others is the
	// connection payload read since baseline minus this channel's own; discount it, but never
	// more than the sibling count's worth of windows that could have been filled BEFORE the
	// baseline (that wire is pre-baseline, so it is not in the gap — subtracting it would
	// undercount). Load wireIn LAST so a concurrent arrival only inflates the gap (overpay).
	others := c.cw.payloadRead.Load() - c.connRead0.Load() - read
	neighbour := others - c.others0.Load()*windowChannelWindowSize
	if neighbour < 0 {
		neighbour = 0
	}
	gap := c.cw.wireIn.Load() - c.baseline.Load() - read - neighbour
	// A packet carries at most windowMaxPacketPayload payload bytes, so reading `read`
	// bytes implies at least read/windowMaxPacketPayload packets, whose framing is wire
	// but not occupancy. Subtract that lower bound: it cannot exceed the real read
	// framing, so occupancy is never undercounted (no evasion). The same for neighbour:
	// all of it came after the baseline.
	gap -= (read/windowMaxPacketPayload + neighbour/windowMaxPacketPayload) * windowMinFrame
	if gap <= 0 {
		return 0
	}
	if est := gap * windowKNum / windowKDen; est < windowCapPerChannel {
		return est
	}
	return windowCapPerChannel
}

// Close closes the channel. It stays charged, now without a session slot, until x/crypto
// ended it too (leave): a client that does not answer the close can still hold a full window.
func (c *windowChannel) Close() error {
	c.chargeEnded() // before the slot: a channel is never without a charge
	c.slotted.Store(false)
	c.closed.Store(true)
	c.leave()
	c.idle.Load().awaitAnswer(c)
	return c.Channel.Close()
}
