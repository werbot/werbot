package gateway

import (
	"errors"
	"io"
	"log/slog"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
)

// The bounds of the calls left behind (sshClient.do). A session leaves two or three.
// They count calls that wait, 32 KiB and a stack each, so about 0.7 MiB for a connection
// and 2.5 MiB for a person. A channel without a waiting call is not among them: it counts
// in held, in the window budget and among the windowMaxChannelsPerConn channels of its
// connection. Besides its input it holds up to 96 KiB (16 KiB of its own and two packet
// buffers of x/crypto, for the output and for stderr). windowMaxUnanswered of them may stay
// longer than windowAnswerGrace, 6 MiB for a connection.
const (
	maxLeftConn   = 16
	maxLeftPerson = 64
)

const (
	limitReason = "no session is left and a call waits for the client"
	lostReason  = "no session is left, the access is gone and the client has not answered"
)

// leftAccessCheck is how often a connection that waits for a client checks its access.
const leftAccessCheck = 5 * time.Second

// leftLimit is how long a connection without a session waits for a client that still reads.
const leftLimit = 5 * time.Minute

// undecidedLimit is how long the access of a session that is over may stay undecided
// because its long command finds no place (granted).
const undecidedLimit = time.Minute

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
	answer time.Duration // the wait for the answer to the close of a channel

	held  map[*sshClient]int // channels that count in the window budget, by session (windowChannel.leave)
	late  int                // of held: the client has not answered their close within answer
	left  int
	by    map[*sshClient]int // left by session
	last  *sshClient         // that left the last call or channel
	wait  *time.Timer        // nil: a session runs, or nothing is left
	until time.Time          // wait: when it is over
	over  string             // why the wait is over, "": it is not
	cut   bool               // closed for them

	holding int // sessions that Open decides about and that began before the wait was over
}

// clientCutOff reports whether the client of a session that ended with cause gets only
// the short wait, because its access is gone: revoked, over with the support access,
// terminated (by an administrator, the server or a gate), or not to be confirmed in a
// strict organization or by a held or removed gateway. A session whose input was dropped
// counts as one. Any other end is false, an unknown one too: to close early costs a user
// output, to wait costs calls that are bounded. A drain closes every connection itself.
// What still reaches the target: accessTaken.
func clientCutOff(cause error) bool {
	c, _ := errors.AsType[endCause](cause)
	switch c {
	case causeRevoked, causeSupport, causeStale, causeRemoved, causeOverflow, endCause("terminated"):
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
		c.waitLeft(cl) // for channels that are left
		c.rest()
		return
	}
	c.answered(cl)
}

// answered starts the wait anew once nothing is left of cl, when it was the last one without
// access: the wait was short for it, not for those the client still holds. c.mu is held.
func (c *connIdle) answered(cl *sshClient) {
	if c.wait != nil && cl.noAccess() && c.leftBehind() && !c.anyLeft((*sshClient).noAccess) {
		c.stopWait()
		c.waitLeft(nil)
	}
}

// hold counts a channel of cl.
func (c *connIdle) hold(cl *sshClient) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held[cl]++
}

// free counts a channel of cl out: nothing holds it any more.
func (c *connIdle) free(cl *sshClient) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.held[cl]--; c.held[cl] == 0 {
		delete(c.held, cl)
	}
	if !c.leftBehind() {
		c.stopWait()
	}
	c.answered(cl)
}

// endHeld notes that the session of cl is over. A channel it still holds has no call that
// waits: its output fit the window of the client, or it had none. Such a client is not
// bound by the wait for calls, only by the access of the session. c.mu is held.
func (c *connIdle) endHeld(cl *sshClient) {
	cl.over = cl.granted != nil // it ran
	cl.lost = cl.cause != nil && clientCutOff(cl.cause())
	if c.held[cl] > 0 {
		c.last = cl
	}
}

// leftBehind reports whether a session that is over left a call or a channel behind.
func (c *leftCalls) leftBehind() bool { return c.anyLeft(func(*sshClient) bool { return true }) }

// waitLeft limits how long a connection without a session waits for a client that
// still holds calls; ended is the client of the session that was the last one. If
// that session left calls and lost its access, the wait is over. If an older one did,
// what the last one still has to say gets a grace. Otherwise the user may read on in
// a pager. A session that opens and the client's answer end the wait. For a
// channel left behind without a call the idle limit of the connection goes on, and its access
// is checked. c.mu is held.
func (c *connIdle) waitLeft(ended *sshClient) {
	if c.running > 0 || c.closed || c.over != "" || !c.leftBehind() {
		return
	}
	if c.wait == nil && c.by[ended] > 0 && ended.taken {
		c.setOver(lostReason)
		return
	}
	d := c.limit
	switch {
	case c.anyLeft((*sshClient).noAccess):
		d = c.grace
	case c.left == 0: // channels only: the idle limit of the connection goes on
		d = math.MaxInt64
	}
	if until := time.Now().Add(d); c.wait == nil || until.Before(c.until) {
		c.stopWait()
		c.until = until
		c.armWait()
	}
}

// anyLeft reports whether f holds for a session that left a call or, over, a channel behind.
func (c *leftCalls) anyLeft(f func(*sshClient) bool) bool {
	for cl := range c.by {
		if f(cl) {
			return true
		}
	}
	for cl := range c.held {
		if cl.over && f(cl) {
			return true
		}
	}
	return false
}

// noAccess reports whether the end of the session took its access away. taken is read only
// after left closed: until then the watch may write it.
func (cl *sshClient) noAccess() bool { return cl.lost || closed(cl.left) && cl.taken }

// armWait sets wait to the next check of the access, or to the end of the wait.
func (c *connIdle) armWait() {
	var t *time.Timer
	t = time.AfterFunc(min(leftAccessCheck, time.Until(c.until)), func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		switch {
		case c.wait != t: // stopped meanwhile
		case !time.Now().Before(c.until):
			c.setOver(limitReason)
		case c.anyLeft(func(cl *sshClient) bool { return !cl.noAccess() && !cl.granted() }):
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
