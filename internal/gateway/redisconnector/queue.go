package redisconnector

import (
	"bufio"
	"cmp"
	"errors"
	"sync"
	"time"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// maxPending bounds the replies a session waits for; a client that
// pipelines more waits for room.
const maxPending = 4096

// headSize is how much of a barrier's reply the session reads.
const headSize = 64

// errClosed is a wait the end of the session cut short.
var errClosed = errors.New("redis: session closed")

// slot is the place of one command's reply. local is a reply of the
// gateway: no database reply answers it, it goes to the client in its
// turn. Any other slot takes the database's next reply that is not a push
// frame: swap drops it and sends swap instead, barrier keeps its first
// bytes for the session (SELECT, HELLO), pass makes every later frame go
// to the client as it comes (SUBSCRIBE, MONITOR). A mark takes no reply:
// once every reply before it is sent, frames pass through (a RESP3
// SUBSCRIBE, whose confirmations are push frames). e is logged once the
// reply is copied, a mark's when it is taken.
type slot struct {
	e       dbproxy.Entry
	start   time.Time
	local   []byte
	swap    []byte
	barrier bool
	pass    bool
	mark    bool
	end     int64 // the bytes sent to the database up to the end of the command
}

// queue keeps the order of the replies under pipelining: the session adds
// a slot per command, the database reader takes them in turn. Only queue
// writes to the client, under wmu; mu is taken before wmu.
type queue struct {
	mu     sync.Mutex
	cond   sync.Cond // a slot is answered, or the queue closed
	slots  []slot
	first  int
	closed bool
	head   []byte // of the last barrier's reply

	wmu sync.Mutex
	cw  *bufio.Writer
}

func newQueue(cw *bufio.Writer) *queue {
	q := &queue{cw: cw}
	q.cond.L = &q.mu
	return q
}

func (q *queue) len() int { return len(q.slots) - q.first }

// full reports whether the next slot would wait for room.
func (q *queue) full() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.len() >= maxPending
}

// add queues sl once there is room; errClosed once the queue closed: sl is
// left for unanswered.
func (q *queue) add(sl slot) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	open := q.room()
	q.slots = append(q.slots, sl)
	if !open {
		return errClosed
	}
	return nil
}

// unanswered logs, once the session is over, the commands that still wait
// for their replies: with dbproxy.NoReply unless the gateway refused them. One
// that ends past sent, the bytes the database took, did not go out whole: it
// has a line only when it was refused.
func (q *queue) unanswered(sent int64, log func(dbproxy.Entry)) {
	for _, sl := range q.slots[q.first:] {
		if sl.local == nil && (sl.end <= sent || sl.e.Decision == "deny") {
			sl.e.Error, sl.e.DurationUS = cmp.Or(sl.e.Error, dbproxy.NoReply), time.Since(sl.start).Microseconds()
			log(sl.e)
		}
	}
}

// room waits, with mu held, until a slot fits; false once the queue closed.
func (q *queue) room() bool {
	for q.len() >= maxPending && !q.closed {
		q.cond.Wait()
	}
	return !q.closed
}

// local sends the gateway's reply p: at once when no reply is due before
// it, else in its turn.
func (q *queue) local(p []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	switch {
	case !q.room():
		return errClosed
	case q.len() > 0:
		q.slots = append(q.slots, slot{local: p})
		return nil
	}
	q.wmu.Lock()
	defer q.wmu.Unlock()
	if _, err := q.cw.Write(p); err != nil {
		return err
	}
	return q.cw.Flush()
}

// idle waits until every queued reply is sent and returns the head of the
// last barrier's reply; errClosed when the session ended first.
func (q *queue) idle() ([]byte, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.len() > 0 && !q.closed {
		q.cond.Wait()
	}
	if q.len() > 0 {
		return nil, errClosed
	}
	return q.head, nil
}

// next is the slot the database's next reply answers.
func (q *queue) next() (slot, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.len() == 0 {
		return slot{}, false
	}
	return q.slots[q.first], true
}

// done drops the answered slot (a barrier's with the head of its reply),
// sends the gateway's replies queued behind it and flushes once nothing
// is due.
func (q *queue) done(head []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	defer q.cond.Broadcast()
	if head != nil {
		q.head = head
	}
	q.pop()
	q.wmu.Lock()
	defer q.wmu.Unlock()
	var err error
	for q.len() > 0 && q.slots[q.first].local != nil {
		_, werr := q.cw.Write(q.slots[q.first].local)
		err = cmp.Or(err, werr)
		q.pop()
	}
	if q.len() == 0 {
		err = cmp.Or(err, q.cw.Flush())
	}
	return err
}

func (q *queue) pop() {
	q.slots[q.first] = slot{}
	q.first++
	switch {
	case q.first == len(q.slots):
		q.slots, q.first = q.slots[:0], 0
	case q.first >= maxPending:
		q.slots, q.first = q.slots[:copy(q.slots, q.slots[q.first:])], 0
	}
}

// close ends every wait; later slots are refused.
func (q *queue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.cond.Broadcast()
}

// flush sends what the client writer holds.
func (q *queue) flush() error {
	q.wmu.Lock()
	defer q.wmu.Unlock()
	return q.cw.Flush()
}
