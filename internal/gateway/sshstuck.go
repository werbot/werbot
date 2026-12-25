package gateway

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"
	gossh "golang.org/x/crypto/ssh"
)

// sshClient is the client side of one session. Close of an SSH channel ends no
// call that waits for the client: a Write waits for its window, a Read for its
// answer to the close. A client that gives neither, a stopped process for one,
// keeps the session and its slot past the end; watch frees them when that end
// took the access away. A session that needs longer for itself (a recording, the
// release of a credential) waits in no such call and is left alone.
type sshClient struct {
	calls atomic.Int64 // calls that wait for the client and keep the session from ending
	ch    *sshChannel  // the session's own channel; nil: a remote forward, which has one per connection, and a child
	grace time.Duration
	conn  io.Closer // the SSH connection
	log   *slog.Logger
	id    uuid.UUID
	ended chan struct{} // closed once Run returned

	parent *sshClient // of a child: whose calls wait for the client
}

// sshClientKey holds the *sshClient of a session on the context of its Run.
type sshClientKey struct{}

// run is Run of s on c for the client cl on the connection of ctx.
func (h *sshHandler) run(ctx context.Context, cl *sshClient, s *Session, c Connector) error {
	cl.conn, _ = ctx.Value(ssh.ContextKeyConn).(gossh.Conn)
	cl.grace, cl.log, cl.id, cl.ended = h.stuckGrace, h.log, s.ID, make(chan struct{})
	defer close(cl.ended)
	return h.p.Run(context.WithValue(ctx, sshClientKey{}, cl), s, c)
}

// ofParent is ctx for the Run of a child with cl, a client that watches the one of
// its parent, served under pctx. For what is no SSH connection it is ctx: a front of
// its own ends the writes of a child itself. After an end that took no access away
// nothing is closed, for the channel is the parent's.
func (cl *sshClient) ofParent(ctx, pctx context.Context) context.Context {
	cl.parent, _ = pctx.Value(sshClientKey{}).(*sshClient)
	if cl.parent == nil {
		return ctx
	}
	cl.grace, cl.conn, cl.log = cl.parent.grace, cl.parent.conn, cl.parent.log
	return context.WithValue(ctx, sshClientKey{}, cl)
}

// watchClient watches the client of the session served under ctx from the end
// of ctx on; a session of another front has none.
func watchClient(ctx context.Context) {
	if cl, _ := ctx.Value(sshClientKey{}).(*sshClient); cl != nil {
		context.AfterFunc(ctx, func() { cl.watch(context.Cause(ctx)) })
	}
}

// accessTaken reports whether cause ended a session because its access is gone:
// revoked, over with the support access, terminated (by an administrator, the server or a gate), or not to be
// confirmed in a strict organization. Any other end is false, an unknown one too.
func accessTaken(cause error) bool {
	switch cause {
	case causeRevoked, causeSupport, causeStale, endCause("terminated"):
		return true
	}
	return false
}

// watch closes the session's channel when calls still wait for the client half
// the grace after the session ended with cause. A client answers that once it
// took what is on its way: x/crypto at once, OpenSSH only when its own output is
// drained, so not behind a paused pager. One whose access was taken has until the
// grace; then watch closes the connection, even if the client still reads, only
// slowly. For any other end the connection and its other sessions stay, and a
// client that never answers keeps the slot until its connection ends.
func (cl *sshClient) watch(cause error) {
	t := time.NewTicker(cl.grace / 2)
	defer t.Stop()
	calls := &cl.calls
	if cl.parent != nil {
		calls = &cl.parent.calls
	}
	for waited := false; ; {
		select {
		case <-cl.ended:
			return
		case <-t.C:
		}
		switch {
		case calls.Load() == 0:
			waited = false
		case !waited:
			if cl.ch != nil {
				go func() { _ = cl.ch.Close() }() // it may wait too
			}
			if !accessTaken(cause) {
				return
			}
			waited = true
		default:
			cl.log.Warn("ssh: connection closed: the client holds a session that is over", "session_id", cl.id, "grace", cl.grace)
			_ = cl.conn.Close()
			return
		}
	}
}

// channel is ch with its calls counted for cl.
func (cl *sshClient) channel(ch gossh.Channel) *sshChannel {
	return &sshChannel{Channel: ch, calls: &cl.calls}
}

// sshChannel counts the calls that keep a session from ending while the client
// does nothing: every Write and Close, and a Read once the channel is closed.
type sshChannel struct {
	gossh.Channel
	calls *atomic.Int64

	mu     sync.Mutex
	reads  int64
	closed bool
}

func (c *sshChannel) Read(p []byte) (int, error) {
	c.reading(1)
	defer c.reading(-1)
	return c.Channel.Read(p)
}

func (c *sshChannel) reading(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads += n
	if c.closed {
		c.calls.Add(n)
	}
}

func (c *sshChannel) Write(p []byte) (int, error) {
	c.calls.Add(1)
	defer c.calls.Add(-1)
	return c.Channel.Write(p)
}

func (c *sshChannel) CloseWrite() error {
	c.calls.Add(1)
	defer c.calls.Add(-1)
	return c.Channel.CloseWrite()
}

func (c *sshChannel) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.calls.Add(c.reads)
	}
	c.mu.Unlock()
	c.calls.Add(1)
	defer c.calls.Add(-1)
	return c.Channel.Close()
}

// Stderr is the extended data of the channel, its writes counted too.
func (c *sshChannel) Stderr() io.ReadWriter { return sshStderr{c.Channel.Stderr(), c.calls} }

type sshStderr struct {
	io.ReadWriter
	calls *atomic.Int64
}

func (e sshStderr) Write(p []byte) (int, error) {
	e.calls.Add(1)
	defer e.calls.Add(-1)
	return e.ReadWriter.Write(p)
}
