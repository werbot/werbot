package gateway

import (
	"io"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

// The bounds of the calls left behind (sshClient.do). A session leaves two or three.
// They count calls that wait, not memory: a channel whose client took the output but
// never answers the close is no longer counted and still holds up to 2.7 MiB.
const (
	maxLeftConn   = 16
	maxLeftPerson = 64
)

const (
	limitReason = "no session is left and a call waits for the client"
	lostReason  = "no session is left, the access is gone and a call waits for the client"
)

// leftCheck is how often a connection that waits for a client checks its access.
const leftCheck = 5 * time.Second

// leftByPerson counts the calls each person left behind on all connections.
type leftByPerson struct {
	mu sync.Mutex
	n  map[uuid.UUID]int
}

// add adds d to the calls of person and returns their number.
func (l *leftByPerson) add(person uuid.UUID, d int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := l.n[person] + d
	if l.n[person] = n; n == 0 {
		delete(l.n, person)
	}
	return n
}

// leftCalls are the calls that sessions of a connection left behind; the mutex of
// its connIdle guards them.
type leftCalls struct {
	conn   io.Closer
	people *leftByPerson
	log    *slog.Logger
	grace  time.Duration // the wait after an end that took the access away
	limit  time.Duration // the wait after any other end

	left  int
	by    map[*sshClient]int // left by session
	last  *sshClient         // that left the last one
	wait  *time.Timer        // nil: a session runs, or no call is left
	until time.Time          // wait: when it is over
	over  string             // why the wait is over, "": it is not
	cut   bool               // closed for them

	holding int // sessions that Open decides about and that began before the wait was over
}

// accessTaken reports whether cause ended a session because its access is gone:
// revoked, over with the support access, terminated (by an administrator, the server
// or a gate), or not to be confirmed in a strict organization. Any other end is false, an unknown one too: to
// close early costs a user output, to wait costs calls that are bounded. A drain
// closes every connection itself.
func accessTaken(cause error) bool {
	switch cause {
	case causeRevoked, causeSupport, causeStale, endCause("terminated"):
		return true
	}
	return false
}

// leave counts a call that the session of cl left behind. Past a bound the
// connection closes, which ends its calls.
func (c *connIdle) leave(cl *sshClient) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.left++
	if c.by[cl]++; c.by[cl] == 0 { // it returned first
		delete(c.by, cl)
	}
	c.last = cl
	switch {
	case c.people.add(cl.person, 1) > maxLeftPerson:
		c.cutLeft("too many calls of the person wait for a client")
	case c.left > maxLeftConn:
		c.cutLeft("too many calls wait for the client")
	default:
		c.waitLeft(cl)
		c.rest()
	}
}

// returned counts a call out again: the client answered or its connection closed.
func (c *connIdle) returned(cl *sshClient) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.left--
	if c.by[cl]--; c.by[cl] == 0 {
		delete(c.by, cl)
	}
	c.people.add(cl.person, -1)
	if c.left == 0 {
		c.stopWait()
		c.rest()
	}
}

// waitLeft limits how long a connection without a session waits for a client that
// still holds calls; ended is the client of the session that was the last one. If
// that session left calls and lost its access, the wait is over. If an older one did,
// what the last one still has to say gets a grace. Otherwise the user may read on in
// a pager. A session that opens and the client's answer end the wait. c.mu is held.
func (c *connIdle) waitLeft(ended *sshClient) {
	if c.running > 0 || c.left == 0 || c.closed || c.over != "" {
		return
	}
	if c.wait == nil && c.by[ended] > 0 && ended.taken {
		c.setOver(lostReason)
		return
	}
	d := c.limit
	if c.anyLeft(func(cl *sshClient) bool { return cl.taken }) {
		d = c.grace
	}
	if until := time.Now().Add(d); c.wait == nil || until.Before(c.until) {
		c.stopWait()
		c.until = until
		c.armWait()
	}
}

// anyLeft reports whether f holds for a session that left a call behind.
func (c *leftCalls) anyLeft(f func(*sshClient) bool) bool {
	return slices.ContainsFunc(slices.Collect(maps.Keys(c.by)), f)
}

// armWait sets wait to the next check of the access, or to the end of the wait.
func (c *connIdle) armWait() {
	var t *time.Timer
	t = time.AfterFunc(min(leftCheck, time.Until(c.until)), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case c.wait != t: // stopped meanwhile
		case !time.Now().Before(c.until):
			c.setOver(limitReason)
		case c.anyLeft(func(cl *sshClient) bool { return !cl.taken && !cl.granted() }):
			c.setOver(lostReason)
		default:
			c.armWait()
		}
	})
	c.wait = t
}

// stopWait ends the wait without a consequence.
func (c *leftCalls) stopWait() {
	c.over = ""
	if c.wait != nil {
		c.wait.Stop()
		c.wait = nil
	}
}

// setOver ends the wait for reason.
func (c *leftCalls) setOver(reason string) {
	c.stopWait()
	c.over = reason
	c.cutOver()
}

// cutOver closes the connection once the wait is over, but not under a session that
// began before and may still open, as one that waits for an approval. One that began
// after it does not count, or a client could hold the connection with refused ones.
func (c *leftCalls) cutOver() {
	if c.over != "" && c.holding == 0 {
		c.cutLeft(c.over)
	}
}

func (c *leftCalls) cutLeft(reason string) {
	c.stopWait()
	if c.cut {
		return
	}
	c.cut = true
	c.log.Warn("ssh: connection closed: the client holds a session that is over", "reason", reason, "session_id", c.last.id, "calls", c.left)
	go func() { _ = c.conn.Close() }() // it may wait for the client too
}
