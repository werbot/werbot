package pgconnector

import "time"

// roomTick is how often a client side that waits for room looks at what holds
// it up; tests shrink it. The session ends after stuckTicks to stuckTicks+1 of
// them in which no place was freed and the client took nothing when no reply
// can come or go out, after busyTicks when the database still runs a statement.
var roomTick = 5 * time.Second

const (
	stuckTicks = 2
	busyTicks  = 12
)

// flushMessage makes the database send the replies it keeps until its buffer
// is full or a Sync comes. In a COPY and after an error it ignores it.
var flushMessage = []byte{'H', 0, 0, 0, 4}

// push queues it, before its message with n body bytes goes to the database,
// once it fits. A batch gets a Flush between two messages after each flushEvery
// bytes, else a client that is held up waits for replies the database keeps.
func (c *clientSide) push(it *item, n int) error {
	if c.unflushed >= flushEvery {
		c.unflushed = 0
		_, _ = c.w.Write(flushMessage) // an error stays in w for the message
	}
	if err := c.room(it); err != nil {
		return err
	}
	it.end = c.in.Sent() + int64(c.w.Buffered()+len(c.hdr)+n) // behind the Flush
	c.q.push(it)
	c.unflushed += it.size + it.kept
	if it.kind == 'S' || it.kind == 'Q' || it.kind == 'F' { // the database sends after these
		c.unflushed = 0
	}
	return nil
}

// room waits until it fits into the queue. Meanwhile the client is not read,
// and the replies to the messages before it, which the database gets first,
// free places. When none does, the limit it does not fit into is the error.
// Never called with out.mu held: the replies need it.
func (c *clientSide) room(it *item) error {
	err := c.q.full(it)
	if err == nil {
		return nil
	}
	if werr := c.w.Flush(); werr != nil {
		return werr
	}
	writes := c.out.writes.Load()
	for ticks := 0; err != nil; {
		select {
		case <-c.q.freed:
			ticks, err = 0, c.q.full(it)
		case <-time.After(roomTick):
			if n := c.out.writes.Load(); n != writes { // the client reads
				writes, ticks = n, 0
			} else if ticks++; c.stuck(ticks) {
				return err
			}
		case <-c.gone:
			return errLeft
		case <-c.ctx.Done():
			return c.ctx.Err()
		}
	}
	return nil
}

// stuck reports whether ticks without progress are enough: fewer are when the
// database skips what it gets, or when a reply waits for the client.
func (c *clientSide) stuck(ticks int) bool {
	return ticks >= busyTicks || ticks >= stuckTicks && (c.q.skip.Load() || c.out.writes.Load()%2 == 1)
}
