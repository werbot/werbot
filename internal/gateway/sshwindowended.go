package gateway

import (
	"cmp"
	"slices"

	"github.com/google/uuid"
)

// A channel that was closed or shed stays in x/crypto until its client answers the close, with
// its output buffers. No session slot bounds such channels and shedding their input does not
// free them, only the answer or the end of the connection does. So they are charged to their
// connection, and a pass may close it for them, also beside a session that runs: one idle
// session would keep them all otherwise.

// chargeEnded charges the connection with what c holds from its close on, once.
func (c *windowChannel) chargeEnded() {
	if c.cw != nil && c.charge.CompareAndSwap(0, windowEndedChannel) {
		c.cw.ended.Add(windowEndedChannel)
	}
}

// releaseEnded gives the charge back once x/crypto ended the channel. A close after that
// charges nothing.
func (c *windowChannel) releaseEnded() {
	if n := c.charge.Swap(-1); n > 0 {
		c.cw.ended.Add(-n)
	}
}

// base is the fixed cost of an open channel without a session slot. A session is bounded by
// MaxSessions, and the charge of an ended channel has it already.
func (c *windowChannel) base() int64 {
	if c.slotted.Load() || c.charge.Load() > 0 {
		return 0
	}
	return windowChannelBase
}

// closeEndedLocked takes connections out of a budget that is over its limit until it is at the
// low-water mark or ended channels hold no more than a quarter of it. The person with the most in
// ended channels loses connections first, those with the most of them first: somebody with a few
// unanswered ends stays beside many small connections of another. It runs before anything live is
// shed. The caller closes the connections. Holds b.mu.
func (b *windowBudget) closeEndedLocked() []*connWindow {
	type cand struct {
		t     *connTrack
		ended int64
	}
	var ended int64
	var cands []cand
	perPerson := map[uuid.UUID]int64{}
	for cw, t := range b.conns {
		if n := cw.ended.Load(); n > 0 {
			ended += n
			perPerson[t.person] += n
			cands = append(cands, cand{t, n})
		}
	}
	if ended <= b.limit/4 {
		return nil
	}
	slices.SortFunc(cands, func(x, y cand) int {
		return cmp.Or(cmp.Compare(perPerson[y.t.person], perPerson[x.t.person]), cmp.Compare(y.ended, x.ended), x.t.start.Compare(y.t.start), cmp.Compare(x.t.seq, y.t.seq))
	})
	low, running := b.limit*windowLowNum/windowLowDen, b.totalLocked()
	var out []*connWindow
	for _, c := range cands {
		if running <= low || ended <= b.limit/4 {
			break
		}
		running -= b.estimate(c.t)
		ended -= c.ended
		for ch := range c.t.channels {
			if ch.slotted.Load() {
				ch.client.Load().cut() // its session ends with the cause, not as closed by the client
			}
		}
		c.t.cw.lastPerson = c.t.person // for the log; not set before the first pass
		b.removeConnLocked(c.t.cw)
		out = append(out, c.t.cw)
	}
	return out
}
