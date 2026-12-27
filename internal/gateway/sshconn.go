package gateway

import (
	"context"
	"encoding/binary"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gliderlabs/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// handshakeKey holds the *time.Timer that closes a connection still unauthenticated.
type handshakeKey struct{}

// handshakeConn is closed by its timer unless authentication stops it first;
// gliderlabs resets conn deadlines on every read, so a deadline cannot do this.
// Close stops the timer, so a failed or finished connection releases it at once,
// and runs closed once: x/crypto closes the conn when the handshake fails.
type handshakeConn struct {
	net.Conn
	timer  *time.Timer
	closed func() // nil: none
	once   sync.Once
}

func newHandshakeConn(ctx ssh.Context, conn net.Conn, timeout time.Duration, closed func()) net.Conn {
	c := &handshakeConn{Conn: conn, closed: closed}
	c.timer = time.AfterFunc(timeout, func() { _ = conn.Close() })
	ctx.SetValue(handshakeKey{}, c.timer)
	return c
}

func (c *handshakeConn) Close() error {
	c.timer.Stop()
	if c.closed != nil {
		c.once.Do(c.closed)
	}
	return c.Conn.Close()
}

// connIdleKey holds the *connIdle of a connection.
type connIdleKey struct{}

// connIdle closes a connection that runs no session for d (Config.IdleTimeout),
// keepalives or not; menu input restarts it. A running session keeps it open: the sweeper ends idle
// sessions by their resource's idle_timeout, which may be longer than d.
type connIdle struct {
	mu      sync.Mutex
	d       time.Duration
	timer   *time.Timer // nil: no limit
	running int
	opening int // sessions that Open decides about
	closed  bool

	leftCalls // what sessions that are over left behind (sshleft.go)
}

func newConnIdle(d time.Duration, left leftCalls) *connIdle {
	left.held = map[*sshClient]int{}
	c := &connIdle{d: d, leftCalls: left}
	if d > 0 {
		c.timer = time.AfterFunc(d, func() { _ = left.conn.Close() })
	}
	return c
}

// rest starts the idle limit anew when nothing keeps the connection: no session,
// also none that Open decides about, and no wait for calls left behind. A channel left
// behind without a call does not keep it. c.mu is held.
func (c *connIdle) rest() {
	switch {
	case c.timer == nil:
	case c.running+c.opening > 0 || c.closed || c.wait != nil && c.left > 0:
		c.timer.Stop()
	default:
		c.timer.Reset(c.d)
	}
}

// begin counts a session that Open decides about, until decided is called. One that
// opened runs and ends the wait for calls left behind, a refused one changes nothing.
func (c *connIdle) begin() (decided func(opened bool)) {
	if c == nil {
		return func(bool) {}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	holds := c.over == ""
	c.opening++
	if holds {
		c.holding++
	}
	c.rest()
	return func(opened bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.opening--
		if holds {
			c.holding--
		}
		if opened {
			c.running++
			c.stopWait()
		}
		c.cutOver()
		c.rest()
	}
}

// end counts the session of cl out.
func (c *connIdle) end(cl *sshClient) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.running--
	c.endHeld(cl)
	c.waitLeft(cl)
	c.rest()
}

// touch restarts the idle limit of the connection of ctx while it runs no
// session: input in the resource menu is activity.
func touch(ctx ssh.Context) {
	c, _ := ctx.Value(connIdleKey{}).(*connIdle)
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rest()
}

// stop releases the timers once the connection is closed.
func (c *connIdle) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.stopWait()
	c.rest()
}

// channelContext is the context of one session channel: the connection's values
// and metadata, canceled when the channel closes or the connection ends.
type channelContext struct {
	ssh.Context
	done   context.Context
	cancel context.CancelFunc
	window atomic.Pointer[Window] // the last window change before shell or exec
	client *sshClient

	ptyTaken     chan struct{} // closed once the handler has read the session's PTY
	ptyTakenOnce sync.Once

	served chan struct{} // closed once gliderlabs reads no more requests of the channel

	wc *windowChannel // the session's window channel, flagged slotted once a session opens (holdSlot)
}

func newChannelContext(ctx ssh.Context) *channelContext {
	c := &channelContext{Context: ctx, ptyTaken: make(chan struct{}), served: make(chan struct{}), client: newSSHClient()}
	c.done, c.client.end = context.WithCancelCause(ctx)
	c.cancel = func() { c.client.end(nil) }
	return c
}

func (c *channelContext) Deadline() (time.Time, bool) { return c.done.Deadline() }
func (c *channelContext) Done() <-chan struct{}       { return c.done.Done() }
func (c *channelContext) Err() error                  { return c.done.Err() }

// Value goes through the channel's cancel context, so a derived context finds
// it (context.Cause is per channel); other keys reach the connection's values,
// SetValue included.
func (c *channelContext) Value(k any) any { return c.done.Value(k) }

// earlyWindow is the last window change sent before shell or exec, nil when none.
func earlyWindow(ctx ssh.Context) *Window {
	if c, ok := ctx.(*channelContext); ok {
		return c.window.Load()
	}
	return nil
}

// ptyRead tells the channel's relay that the handler has read the session's PTY,
// so later window changes may reach gliderlabs, which writes them into it.
func ptyRead(ctx ssh.Context) {
	if c, ok := ctx.(*channelContext); ok {
		c.ptyTakenOnce.Do(func() { close(c.ptyTaken) })
	}
}

// clientOf is the client of the session channel of ctx.
func clientOf(ctx ssh.Context) *sshClient {
	if c, ok := ctx.(*channelContext); ok {
		return c.client
	}
	return newSSHClient()
}

// sessionChannel serves a session channel with gliderlabs, minus window changes
// sent before shell or exec. gliderlabs buffers one window (the pty-req one) and
// blocks its request loop on the next until our handler drains them; the handler
// starts only on shell or exec, so an early window change would hang the channel
// forever, even after the connection closes. The session gets a context canceled
// when its channel closes, with or without a PTY.
func sessionChannel(srv *ssh.Server, conn *gossh.ServerConn, nc gossh.NewChannel, ctx ssh.Context) {
	cctx := newChannelContext(ctx)
	defer close(cctx.served)
	ssh.DefaultSessionHandler(srv, conn, earlyWindowFilter{nc, cctx}, cctx)
}

type earlyWindowFilter struct {
	gossh.NewChannel
	ctx *channelContext
}

// Accept relays the channel requests. Until a shell or exec passes, a window
// change is answered here as gliderlabs would (true only after a pty-req), and
// its size is kept as the initial window. After shell or exec a window change
// waits until the handler has read the PTY (ptyRead) or the channel ends: gliderlabs
// writes the window into the PTY the handler copies. The relay ends, and cancels the
// channel context, when the channel closes.
func (f earlyWindowFilter) Accept() (gossh.Channel, <-chan *gossh.Request, error) {
	wc, in, err := acceptWindow(f.ctx, f.NewChannel, f.ctx.client)
	if err != nil {
		f.ctx.cancel()
		return nil, in, err
	}
	f.ctx.wc = wc
	f.ctx.client.ch = f.ctx.client.channel(wc)
	out := make(chan *gossh.Request)
	go func() {
		defer gossh.DiscardRequests(in) // after a panic: x/crypto waits until they are taken
		defer close(out)
		defer f.ctx.cancel() // x/crypto closes in on channel close and connection end
		started, sawPty, handled := false, false, false
		defer func() { wc.over(!handled) }()
		defer recoverConn(f.ctx.Context, nil)
		var guard requestGuard
		for req := range in {
			if guard.refuses(req) {
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
				continue
			}
			handled = handled || startsHandler(req)
			switch {
			case started:
				if req.Type == "window-change" {
					select {
					case <-f.ctx.ptyTaken:
					case <-f.ctx.Done():
					}
				}
			case req.Type == "window-change":
				f.earlyWindowChange(req, sawPty, out)
				continue
			case req.Type == "pty-req":
				sawPty = true
			case req.Type == "shell" || req.Type == "exec":
				started = true
			}
			f.pass(out, req)
		}
	}()
	return f.ctx.client.ch, out, nil
}

// pass hands req to gliderlabs, or drops it when that reads no more: the relay goes on until
// x/crypto, which waits for it, ends the channel.
func (f earlyWindowFilter) pass(out chan<- *gossh.Request, req *gossh.Request) {
	select {
	case out <- req:
	case <-f.ctx.served:
	}
}

// earlyWindowChange keeps the size of a window change sent before shell or exec
// and answers it. Like gliderlabs, it reads cols and rows from the first 8
// bytes. Replies go in request order, so before replying it hands gliderlabs a
// sentinel: once gliderlabs takes it, every earlier request is
// answered (the sentinel wants no reply, so gliderlabs answers it with nothing).
func (f earlyWindowFilter) earlyWindowChange(req *gossh.Request, sawPty bool, out chan<- *gossh.Request) {
	var cols, rows uint32
	if p := req.Payload; len(p) >= 8 {
		cols, rows = binary.BigEndian.Uint32(p), binary.BigEndian.Uint32(p[4:])
	}
	ok := sawPty && cols > 0 && rows > 0
	if ok {
		f.ctx.window.Store(&Window{Cols: int(cols), Rows: int(rows)})
	}
	if req.WantReply {
		f.pass(out, &gossh.Request{Type: "werbot-sync"})
		_ = req.Reply(ok, nil)
	}
}
