package gateway

import (
	"context"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"
)

// A channel holds memory from its open until two things are true: the gateway closed it,
// so nobody here reads what is left in its buffer, and x/crypto ended it, because the client
// answered the close or the connection is gone. A client may never answer. So the window
// budget, the channel count of the connection and connIdle keep a channel until both are
// true (leave), not until Close.

// acceptWindow accepts nc on the connection of ctx for the client cl.
func acceptWindow(ctx ssh.Context, nc gossh.NewChannel, cl *sshClient) (*windowChannel, <-chan *gossh.Request, error) {
	ch, reqs, err := nc.Accept()
	if err != nil {
		return nil, reqs, err
	}
	wc := holdWindow(ctx, ch, cl)
	if counted, ok := nc.(*countedChannel); ok {
		counted.accepted, wc.uncount = true, func() { wc.cw.chans.Add(-1) }
	}
	return wc, reqs, nil
}

// holdWindow is ch, a channel of cl on the connection of ctx, counted until leave.
// Its requests must go to discard, or over must follow their end.
func holdWindow(ctx ssh.Context, ch gossh.Channel, cl *sshClient) *windowChannel {
	cw := connWindowOf(ctx)
	var b *windowBudget // nil: a test without a connection
	if cw != nil {
		b = cw.budget
	}
	wc := newWindowChannel(ch, cw, b, personOf(ctx))
	wc.client.Store(cl)
	idle, _ := ctx.Value(connIdleKey{}).(*connIdle)
	wc.idle.Store(idle)
	idle.hold(cl)
	return wc
}

// discard answers the requests of the channel with no until x/crypto ends it.
func (c *windowChannel) discard(reqs <-chan *gossh.Request) {
	gossh.DiscardRequests(reqs)
	c.over(false)
}

// over tells that x/crypto ended the channel; unused: no handler will close it.
func (c *windowChannel) over(unused bool) {
	c.ended.Store(true)
	c.releaseEnded()
	c.idle.Load().closeAnswered(c)
	c.dropRest()
	if unused {
		c.closed.Store(true)
	}
	c.leave()
}

// dropInput gives up the input of the session of ctx, whose connector has returned.
func dropInput(ctx context.Context) {
	cl, _ := ctx.Value(sshClientKey{}).(*sshClient)
	if cl == nil || cl.ch == nil {
		return
	}
	if wc, ok := cl.ch.Channel.(*windowChannel); ok {
		wc.spent.Store(true)
		wc.dropRest()
	}
}

// dropRest frees the input that nobody read once the session is over and x/crypto ended the
// channel. The session keeps the channel until its end is written, which can take long, and
// the budget has forgotten a connection that is gone. No read waits: the input has its end.
// What is dropped is not counted as read: a pass may have left the connection out already.
// The end does not wait for it: a read from before may still write its window adjust to a
// client that takes nothing.
func (c *windowChannel) dropRest() {
	if !c.spent.Load() || !c.ended.Load() {
		return
	}
	c.shed.Store(true) // a reader that is left gets no input with a gap
	go func() {
		c.reading.Lock()
		defer c.reading.Unlock()
		bp := bufPool.Get().(*[]byte)
		defer bufPool.Put(bp)
		for n := 1; n > 0; { // an error with data is one of the window adjust
			n, _ = c.Channel.Read(*bp)
		}
	}()
}

// leave takes the channel out of every count once nothing holds its memory any more.
func (c *windowChannel) leave() {
	if !c.closed.Load() || !c.ended.Load() || c.left.Swap(true) {
		return
	}
	if c.budget != nil {
		c.budget.deregister(c.cw, c)
	}
	if c.uncount != nil {
		c.uncount()
	}
	c.idle.Load().free(c.client.Load())
}

// takeForwarded counts one more connection to a remote forward among the channels of the
// connection; false: there is no place for it.
func (cw *connWindow) takeForwarded() bool {
	if cw.forwarded.Add(1) <= windowMaxChannelsPerConn-windowOwnChannels {
		if cw.chans.Add(1) <= windowMaxChannelsPerConn {
			return true
		}
		cw.chans.Add(-1)
	}
	cw.forwarded.Add(-1)
	return false
}

// leaveForwarded takes back one takeForwarded.
func (cw *connWindow) leaveForwarded() {
	cw.chans.Add(-1)
	cw.forwarded.Add(-1)
}

// holdSlot marks the session channel of ctx as one whose session holds a slot: it pays no
// base cost, MaxSessions bounds it.
func holdSlot(ctx ssh.Context) {
	if c, ok := ctx.(*channelContext); ok {
		c.wc.slotted.Store(true)
	}
}

// registerConnWindow tracks the authenticated connection with the window budget so a
// sessionless connection is charged its base cost and can be evicted when the budget is
// full. Idempotent: x/crypto may call auth more than once per connection.
func registerConnWindow(ctx ssh.Context, person uuid.UUID) {
	if cw := connWindowOf(ctx); cw != nil && cw.budget != nil {
		cw.budget.registerConn(cw, person)
	}
}
