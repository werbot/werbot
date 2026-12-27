package gateway

import (
	"cmp"
	"net"
	"slices"
	"syscall"
	"time"

	"github.com/google/uuid"
)

// A shed channel gives its memory back once its close is written. A client that takes its
// output slowly or not at all holds that up, and what is held up over the ceiling stops input.
// So a connection that lost a channel closes
//   - over the ceiling, where the busiest person waits: when its client took nothing for
//     windowStallMax;
//   - over the highest ceiling, where everybody waits: windowStallAll after it lost the channel,
//     whatever its client takes, the one that holds most first and no more than are needed;
//   - in any case windowDrainMax after it lost the channel, and before when its client takes too
//     little (cutSlow).
// As long as it lost nothing, its client may stand still.

// outputProgress is what a client took from its connection so far; it changes when the client
// takes something.
type outputProgress struct {
	written int64 // by writes that returned
	queued  int   // in the socket; -1: the transport has none to ask, only written tells
}

// windowStall is a connection with a shed channel that is not freed yet.
type windowStall struct {
	took  outputProgress
	since time.Time // of took
	first time.Time // the pass that saw the shed channel first
	cut   bool      // closed for it
}

// stalledLocked are the connections to close now. It keeps b.stalls: the connections with a
// shed channel, each with the time since its client took something. What waits is not always a
// write: a client that leaves a new key exchange open holds the close up without one. Caller
// holds b.mu.
func (b *windowBudget) stalledLocked(now time.Time, pinned int64) []*connWindow {
	var out, waited []*connWindow
	over := pinned - b.otherCeil() // what is to go so that not everybody waits
	stalls := map[*connWindow]*windowStall{}
	for ch := range b.shed {
		if stalls[ch.cw] != nil {
			continue
		}
		took := outputProgress{ch.cw.written.Load(), sendQueueOf(ch.cw.conn)}
		s := b.stalls[ch.cw]
		if s == nil {
			s = &windowStall{took: took, since: now, first: now}
		} else if s.took != took {
			s.took, s.since = took, now
		}
		stalls[ch.cw] = s
		held := now.Sub(s.first)
		switch {
		case s.cut:
			over -= ch.cw.shed // it is on its way
		case held >= windowDrainMax || pinned > b.hotCeil() && now.Sub(s.since) >= windowStallMax:
			s.cut = true
			over -= ch.cw.shed
			out = append(out, ch.cw)
		case held >= windowStallAll:
			waited = append(waited, ch.cw)
		}
	}
	slices.SortFunc(waited, func(x, y *connWindow) int { return cmp.Compare(y.shed, x.shed) })
	for _, cw := range waited {
		if over <= 0 {
			break
		}
		stalls[cw].cut = true
		over -= cw.shed
		out = append(out, cw)
	}
	b.stalls = stalls
	return out
}

// cutSlow returns what closes cw unless its client took windowDrainMin since the last call. The
// close of a shed channel waits behind the output, and a slow client that reads gets to it.
func (cw *connWindow) cutSlow() func() bool {
	taken := func() int64 { return cw.written.Load() - int64(max(sendQueueOf(cw.conn), 0)) }
	last := taken()
	return func() bool {
		now := taken()
		if now-last >= windowDrainMin {
			last = now
			return false
		}
		if cw.conn != nil {
			_ = cw.conn.Close()
		}
		return true
	}
}

// logStalled tells why conns close, one line for a person.
func (b *windowBudget) logStalled(conns []*connWindow) {
	lg := b.logger.Load()
	if lg == nil {
		return
	}
	people := map[uuid.UUID]int{}
	b.mu.Lock()
	for _, cw := range conns {
		people[cw.lastPerson]++
	}
	b.mu.Unlock()
	for person, n := range people {
		lg.Warn("ssh: connections closed: the window budget is over its ceiling, they lost a channel that did not empty in time",
			"user_id", person, "connections", n)
	}
}

// Write counts what the client takes.
func (c windowConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.cw.written.Add(int64(n))
	return n, err
}

// sendQueueOf is the number of bytes in the socket of conn that its peer did not take yet, -1
// when conn has no socket of its own.
func sendQueueOf(conn any) int {
	if pc, ok := conn.(interface{ Raw() net.Conn }); ok { // PROXY protocol: the socket under it
		conn = pc.Raw()
	}
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return -1
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return -1
	}
	n := -1
	if err := rc.Control(func(fd uintptr) {
		if q, err := sendQueue(int(fd)); err == nil {
			n = q
		}
	}); err != nil {
		return -1
	}
	return n
}
