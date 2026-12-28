package gateway

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// windowHolder is one person's charged memory, for the eviction log's top-holders summary.
type windowHolder struct {
	id    uuid.UUID
	bytes int64
}

// Budget eviction, sweeper and metrics (accounting is in
// sshwindowbudget.go). Eviction is what holds the HARD memory bound: the read-path throttle
// (sshwindowthrottle.go) only slows over-limit connections to buy this pass time, so the ceiling
// rests here, not on the throttle. Eviction fires immediately when the whole budget is over its
// limit — there is no below-limit patience and no multi-tick hysteresis — and drops the
// budget to the low-water mark in one pass of two phases. Phase 1 sheds the biggest
// channel windows (the window flood), so a session-bearing connection loses only its
// flooding channel; the channel is closed AND drained so the x/crypto buffer is reclaimed
// even when the client never cooperates. Phase 2 runs only when the budget is still over
// because of per-connection base cost (many sessionless logins) and closes whole
// SESSIONLESS connections. Each phase takes, among the people over a quarter of the budget
// (the throttle-order THRESHOLD), from the one who holds most at that moment (windowShares); the
// global biggest when no person is over it, with a deterministic tie-break — never Go's map order.
// The phases stay one after the other: the channels of all these people go before the first
// connection of any of them, also when most of the largest share is connections.
// Before both, connections close for their ended channels when those hold more than a quarter
// of the budget (sshwindowended.go).
// What was shed and is still draining does not make a pass shed more: it is on its way out.
// It stays in pinned, so the throttle keeps new input from taking its place before it is gone.
// Its client can still fill the rest of the window, so every pass measures it again. When the
// client holds the close up, the connection closes (sshwindowstall.go).

// sweep is one period of the background sweeper: reset blocked-empty channels, then
// recompute, evict and drain. It runs on its own goroutine, off every transport read loop.
func (b *windowBudget) sweep(now time.Time) {
	b.mu.Lock()
	for _, t := range b.conns {
		for ch := range t.channels {
			ch.maybeResetBlocked()
		}
		t.settle()
	}
	b.mu.Unlock()
	chV, connV := b.recomputeAndEvict(now)
	b.drainVictims(chV, connV)
}

// recomputeAndEvict MEASURES the memory held, records it as the throttle basis (pinned,
// including bytes still draining), and — only when it is over the limit — evicts the
// biggest holders to the low-water mark. The common case (a drained flood, total ~0) does
// one O(channels) scan with no allocation and no eviction. It keeps input that arrived
// DURING the pass (subtracts the start value, never Store(0)), wakes waiters BEFORE the
// slow close+drain, and RETURNS the victims for the caller to drain outside b.mu. Caller must
// drainVictims.
func (b *windowBudget) recomputeAndEvict(now time.Time) ([]*windowChannel, []*connWindow) {
	start := b.wireSince.Load() // SNAPSHOT INPUT BEFORE the channel walk: input during the pass is kept
	var chVictims []*windowChannel
	var connVictims []*connWindow
	var stalled, unanswered []*connWindow
	var pinned int64
	var logNow bool
	var topHolders []windowHolder
	var preHolders map[uuid.UUID]int64 // per-person memory BEFORE eviction: who the eviction hit, for the log
	func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.measureShedLocked()
		if b.totalLocked() > b.limit {
			preHolders = map[uuid.UUID]int64{}
			for _, t := range b.conns {
				preHolders[t.person] += b.estimate(t)
			}
			for p, d := range b.drainingBy {
				preHolders[p] += d
			}
			unanswered = b.closeEndedLocked()
			chVictims, connVictims = b.evictToLowWaterLocked(now)
			connVictims = append(connVictims, unanswered...)
		}
		for _, v := range chVictims { // evicted window memory is still held until its drain frees it
			b.shed[v] = struct{}{}
			if b.evicted != nil {
				b.evicted[v.drainPerson]++ // per-person eviction tally (Bob-break diagnosis)
			}
		}
		b.measureShedLocked()
		for _, cw := range connVictims {
			if b.evicted != nil {
				b.evicted[cw.lastPerson]++
			}
		}
		// One post-eviction pass: sum the survivors (T), aggregate per person INCLUDING the
		// person's still-draining evicted memory, and flag each connection whose owner is hot
		// (holds more than a quarter of the budget). Draining is part of the owner's charge, so a
		// person whose channels were just evicted stays hot while that memory drains.
		perPerson := map[uuid.UUID]int64{}
		var total int64
		for _, t := range b.conns {
			e := b.estimate(t)
			perPerson[t.person] += e
			total += e
		}
		for p, d := range b.drainingBy {
			perPerson[p] += d
		}
		threshold := b.limit / 4
		for _, t := range b.conns {
			t.cw.lastPerson = t.person
			t.cw.personHot.Store(perPerson[t.person] > threshold)
		}
		readStart := b.payloadReadSince.Load() // SNAPSHOT READ AFTER the walk: reads during the pass are kept
		pinned = total + b.draining.Load()
		b.pinned.Store(pinned)
		stalled = b.stalledLocked(now, pinned)
		b.wireSince.Add(-start)            // subtract, never zero: keeps input that arrived during the pass
		b.payloadReadSince.Add(-readStart) // subtract, never zero: keeps reads during the pass
		if m := b.live() - pinned; m < b.invMargin.Load() {
			b.invMargin.Store(m) // right after the reset, with no new reads, Λ must be ≥ T: margin ≥ 0
		}
		b.lastReco.Store(now.UnixNano())
		logNow = len(chVictims)+len(connVictims) > 0 && now.Sub(b.lastLog) >= windowLogEvery
		if logNow {
			b.lastLog = now
			// Top holders by charged memory BEFORE this eviction: who the eviction hit and their
			// share of the budget. user_id only (the identifier the session journal already
			// carries); no login or other private field. Rate-limited to once per windowLogEvery.
			for id, used := range preHolders {
				topHolders = append(topHolders, windowHolder{id, used})
			}
			sort.Slice(topHolders, func(i, j int) bool { return topHolders[i].bytes > topHolders[j].bytes })
			if len(topHolders) > 3 {
				topHolders = topHolders[:3]
			}
		}
		if g := b.gauge.Load(); g != nil {
			g.Set(pinned)
		}
	}()
	b.logClosed(stalled, "the window budget is over its ceiling, they lost a channel that did not empty in time")
	b.logClosed(unanswered, "the window budget is over its limit and their client has not answered the end of the most channels")
	connVictims = append(connVictims, stalled...)
	evicted := len(chVictims) + len(connVictims)
	b.broadcastRelief() // every recompute wakes waiters so they re-check admit
	if evicted > 0 {
		if c := b.refusedC.Load(); c != nil {
			c.Add(uint64(evicted))
		}
		if logNow {
			if lg := b.logger.Load(); lg != nil {
				parts := make([]string, 0, len(topHolders))
				for _, h := range topHolders {
					parts = append(parts, fmt.Sprintf("%s=%d%%", h.id, h.bytes*100/b.limit)) // share of the budget limit
				}
				lg.Warn("ssh: window budget full, evicting the busiest holders",
					"evicted", evicted, "connections_closed", len(connVictims), "pinned_bytes", pinned, "limit_bytes", b.limit,
					"top_holders", strings.Join(parts, " "))
			}
		}
	}
	return chVictims, connVictims
}

// drainVictims closes and drains the evicted holders, each on a goroutine of its own, so it
// returns at once: a shed channel is closed and drained so its x/crypto buffer is freed (and
// b.draining is decremented when done); a sessionless connection is closed whole.
func (b *windowBudget) drainVictims(chVictims []*windowChannel, connVictims []*connWindow) {
	for _, v := range chVictims {
		v.evictDrain(windowDrainGrace)
	}
	for _, cw := range connVictims {
		if cw != nil && cw.conn != nil {
			go func() { _ = cw.conn.Close() }() // it may wait for the client
		}
	}
}

// evictToLowWaterLocked drops the budget back under the low-water mark in one bounded
// pass of two phases (see the file header). Each loop is bounded by a count so it always
// terminates, and each stop condition reads the same occupancy basis the chooser ranks
// by, so neither loop can churn. Returns the shed channels and the closed connections for
// the caller to reclaim outside b.mu. Holds b.mu.
func (b *windowBudget) evictToLowWaterLocked(now time.Time) ([]*windowChannel, []*connWindow) {
	low := b.limit * windowLowNum / windowLowDen
	running := b.totalLocked() // without what is still draining; each shed subtracts its exact contribution

	// Phase 1: rank every channel ONCE and take from the top. No per-victim re-scan — running
	// is adjusted by the channel's own score, plus the per-connection base that reappears when
	// a connection loses its last slotted channel (sessionless flip). The order is: only hot
	// people (the pre-filter below), of them the one who holds most after what this pass took
	// already, and of that person's channels STUCK before LIVE ones, then by shed score. A LIVE
	// channel (buffer emptied within windowTick: an honest transfer the client is still draining)
	// is shed LAST of them, only when the stuck channels do not free enough — so a transient
	// honest burst is not evicted ahead of a genuinely jammed channel.
	perPerson, threshold, anyHot := b.hotLocked()
	type chCand struct {
		ch    *windowChannel
		t     *connTrack
		occ   int64
		score int64
		stuck bool
	}
	var cands []chCand
	slottedLeft, left := map[*connTrack]int{}, map[*connTrack]int64{}
	for _, t := range b.conns {
		left[t] = t.held()
		for ch := range t.channels {
			if ch.slotted.Load() {
				slottedLeft[t]++
			}
		}
		if anyHot && perPerson[t.person] <= threshold {
			continue // a person is over the threshold: shed only from those people's channels
		}
		for ch := range t.channels {
			occ := min(ch.occupancy(), left[t])
			cands = append(cands, chCand{ch, t, occ, chScore(ch, occ), ch.isStuck(now) && occ > windowStuckMin})
		}
	}
	sort.Slice(cands, func(i, j int) bool {
		a, c := cands[i], cands[j]
		switch {
		case a.stuck != c.stuck:
			return a.stuck // stuck channels evicted before live ones
		case a.score != c.score:
			return a.score > c.score
		case !a.t.start.Equal(c.t.start):
			return a.t.start.Before(c.t.start)
		default:
			return a.ch.seq < c.ch.seq
		}
	})
	shares := newWindowShares(perPerson, anyHot)
	for i, cd := range cands {
		shares.add(cd.t.person, i)
	}
	var chOut []*windowChannel
	for i := range shares.all {
		if running <= low {
			break
		}
		cd := cands[i]
		over := max(cd.occ-left[cd.t], 0) // what other victims of its connection account for already
		if cd.score == over {
			continue // it gives nothing back, as an idle slotted session channel (score 0)
		}
		left[cd.t] -= cd.occ - over
		b.removeLocked(cd.ch)
		freed := cd.score - over
		if cd.ch.slotted.Load() {
			slottedLeft[cd.t]--
			if slottedLeft[cd.t] == 0 {
				freed -= windowConnBase + connWire(cd.t.cw) // the connection just became sessionless
			}
		}
		running -= freed
		shares.share[cd.t.person] -= freed
		cd.ch.drainPerson = cd.t.person // lastPerson is unset before the first recompute of a connection
		chOut = append(chOut, cd.ch)
	}

	// Phase 2: still over because of per-connection base (many sessionless logins). Rank the
	// SESSIONLESS connections ONCE and close whole connections from the top.
	var connOut []*connWindow
	if running > low {
		// The people are those of phase 1: when shedding their channels was not enough, the next
		// pass weighs the channels of everybody else before it closes a connection of theirs.
		type connCand struct {
			cw  *connWindow
			t   *connTrack
			est int64
		}
		var ccands []connCand
		for cw, t := range b.conns {
			if hasSession(t) || (anyHot && perPerson[t.person] <= threshold) {
				continue // never close a session-bearing connection; respect the hot filter
			}
			ccands = append(ccands, connCand{cw, t, b.estimate(t)})
		}
		sort.Slice(ccands, func(i, j int) bool {
			a, c := ccands[i], ccands[j]
			switch {
			case a.est != c.est:
				return a.est > c.est
			case !a.t.start.Equal(c.t.start):
				return a.t.start.Before(c.t.start)
			default:
				return a.t.seq < c.t.seq
			}
		})
		for i, cd := range ccands {
			shares.add(cd.t.person, i) // no channel of phase 1 is left in it
		}
		for i := range shares.all {
			if running <= low {
				break
			}
			cd := ccands[i]
			b.removeConnLocked(cd.cw)
			running -= cd.est
			shares.share[cd.t.person] -= cd.est
			connOut = append(connOut, cd.cw)
		}
	}
	return chOut, connOut
}

// hotLocked aggregates the charged memory per person — the live estimate of their connections
// PLUS their still-draining evicted memory — and reports the throttle THRESHOLD (a quarter of
// the budget) and whether any identified person is over it. The people sum to no less than the
// live estimate, so with the budget over its limit and few people one of them is over the
// threshold. Including draining keeps a person whose channels were just mass-evicted hot while
// that memory drains, so the hot filter still targets them and the honest holder is not swept
// up by the global fallback. When someone is hot, eviction targets only that person's holders;
// otherwise the global biggest. Caller holds b.mu.
func (b *windowBudget) hotLocked() (perPerson map[uuid.UUID]int64, threshold int64, anyHot bool) {
	perPerson = map[uuid.UUID]int64{}
	for _, t := range b.conns {
		perPerson[t.person] += b.estimate(t)
	}
	for p, d := range b.drainingBy {
		perPerson[p] += d
	}
	threshold = b.limit / 4
	for _, used := range perPerson {
		if used > threshold {
			anyHot = true
			break
		}
	}
	return perPerson, threshold, anyHot
}

// chScore is a channel's phase-1 shed value: s, its unread window, plus, for a slotless
// channel, its per-channel base. A slotless channel with no window still scores its base,
// so a connection that pins memory by opening many empty slotless channels is
// sheddable; an idle slotted session channel scores 0 and is kept.
func chScore(ch *windowChannel, s int64) int64 {
	return s + ch.base()
}

// removeConnLocked forgets a whole connection (and all its channels) from the budget. The
// connection is closed by drain outside b.mu. Caller holds b.mu.
func (b *windowBudget) removeConnLocked(cw *connWindow) {
	delete(b.conns, cw)
}

// run is the sweeper: one goroutine per budget, off the hot path. It stays a process
// singleton (not tied to a front): the budget is a process memory limit, and
// attachMetrics is idempotent by metric name.
func (b *windowBudget) run(stop <-chan struct{}) {
	t := time.NewTicker(windowTick)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-t.C:
			b.sweep(now)
		}
	}
}

// sshWindow is the process-wide SSH-window budget the accept sites register with.
var sshWindow = newWindowBudget()

// sweepWindow starts the sweeper of sshWindow with the first gateway of the process.
var sweepWindow = sync.OnceFunc(func() { go sshWindow.run(make(chan struct{})) })

// readFunc is a Read as an io.Reader.
type readFunc func(p []byte) (int, error)

func (f readFunc) Read(p []byte) (int, error) { return f(p) }

// evictDrain closes ch and drains its Read into io.Discard so the x/crypto buffer is
// reclaimed even when the client never replies to the close (Close() alone does not free
// it), then decrements the budget's draining counter as soon as the buffer is empty: the
// answer to the close may never come. Close runs on its own
// goroutine so it never stalls the caller. The whole connection is
// force-closed ONLY when Close itself WEDGES — the client stopped reading its TCP socket, or
// takes less than windowDrainMin in a grace, so the close packet cannot be written. A Close
// that returned is honoured: the drain that follows may be slow but it makes progress, so an
// honest sibling session on the same connection is NOT collaterally killed just because the
// drain is large.
//
// Known limit: if a client wedges a channel's Close (never reads its socket), the whole
// connection — including an honest sibling session — is force-closed after windowDrainGrace.
// A session sharing one connection with a deliberately wedged evicted channel can still be
// collateral; a well-behaved client that reads its socket never is.
func (c *windowChannel) evictDrain(grace time.Duration) {
	release := func() {
		if c.budget != nil {
			c.budget.releaseDrain(c)
			c.budget.triggerEvict() // it may not have been enough, and no input may come to start a pass
		}
	}
	if c.Channel == nil {
		release()
		return
	}
	c.shed.Store(true) // before the first read of the discard
	c.client.Load().cut()
	if o := c.origin.Load(); o != nil && c.cw.h != nil { // its session goes on and logs nothing
		c.cw.h.log.Warn("ssh: connection to a remote forward ended, its unread input was over the memory limit of the gateway", "session_id", c.client.Load().id, "origin", o)
	}
	var cut func() bool
	if c.cw != nil {
		cut = c.cw.cutSlow()
	}
	c.chargeEnded()
	c.idle.Load().awaitAnswer(c)
	gracefulChannelClose(struct {
		io.Reader // counts what the drain reads
		io.Closer // not the one of c: that tells that the session is over
	}{readFunc(c.take), c.Channel}, cut, grace, release)
}
