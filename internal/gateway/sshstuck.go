package gateway

import (
	"cmp"
	"context"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gliderlabs/ssh"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// sshClient is the client side of one session. Close of an SSH channel ends no
// call that waits for the client: a Write waits for its window, a Read for its
// answer to the close. So every call runs on a goroutine of its own, with a buffer
// of its own, and once the session is over for the grace (watch) it stops waiting:
// the calls are left behind and end when the client answers or the connection
// closes (sshleft.go). A session that needs longer for itself (a recording, the
// release of a credential) waits in no such call and is left alone.
type sshClient struct {
	calls  atomic.Int64  // calls that wait for the client and keep the session from ending
	ch     *sshChannel   // the session's own channel; nil: a remote forward, which has one per connection
	left   chan struct{} // closed by watch: no call waits for the client any more
	once   sync.Once     // closes left: a session and its children share a client
	grace  time.Duration
	conn   *connIdle               // the SSH connection
	end    context.CancelCauseFunc // ends the session; nil: a remote forward, which goes on without one of its channels
	id     uuid.UUID
	person uuid.UUID
	ended  chan struct{} // closed once Run returned

	// for the time after the session: set before left closes
	taken   bool         // the end took the access away (clientCutOff)
	granted func() bool  // whether the session would still be allowed
	cause   func() error // why the session ended; nil: it was not watched

	over bool // the session is over, set by connIdle.end under its mutex
	lost bool // like taken, for a session whose calls all returned; set with over

	parent *sshClient // of a child: whose calls wait for the client
}

func newSSHClient() *sshClient { return &sshClient{left: make(chan struct{})} }

// cut ends the session of cl because its channel was shed.
func (cl *sshClient) cut() {
	if cl != nil && cl.end != nil {
		cl.end(causeOverflow)
	}
}

// sshClientKey holds the *sshClient of a session on the context of its Run.
type sshClientKey struct{}

// granted reports, also after session id is over, whether the current policy and the
// time of a support access would still allow it. A long command that finds no place at
// once passes until the next time it is asked, for at most undecidedLimit; what does not
// depend on the command is decided all the same. One connection asks at a time.
func (p *Pipeline) granted(id uuid.UUID) func() bool {
	e, _ := p.active.evaluationOf(id)
	var undecided time.Time // since when it found no place
	return func() bool {
		pol, now := p.ctl.Policy(), time.Now()
		if !e.accessEnds.IsZero() && !now.Before(e.accessEnds) {
			return false
		}
		if pol == nil {
			return true
		}
		_, cause := p.stale(now)
		var ok bool
		if sqlclass.TryLong(e.req.User.ID.String(), e.req.Command, pol.patternBytes(), func() { _, ok = recheck(pol, e, now) }) {
			undecided = time.Time{}
			return ok && cause == nil
		}
		if undecided.IsZero() {
			undecided = now
		}
		_, ok = recheck(pol, e.beside(), now)
		return ok && cause == nil && now.Sub(undecided) < undecidedLimit
	}
}

// open is Open of r on the connection of ctx for the client cl. The connection counts
// the session from the start of Open, so its idle limit closes no wait for an
// approval, until the returned func is called; a refused session needs no call.
func (h *sshHandler) open(ctx ssh.Context, cl *sshClient, r OpenRequest) (*Session, func(), error) {
	c, _ := ctx.Value(connIdleKey{}).(*connIdle)
	decided := c.begin()
	s, err := h.p.Open(ctx, r)
	decided(err == nil)
	return s, sync.OnceFunc(func() { c.end(cl) }), err
}

// run is Run of s on c for the client cl on the connection of ctx.
func (h *sshHandler) run(ctx context.Context, cl *sshClient, s *Session, c Connector) error {
	cl.conn, _ = ctx.Value(connIdleKey{}).(*connIdle)
	cl.grace, cl.id, cl.person, cl.ended = h.stuckGrace, s.ID, s.User.ID, make(chan struct{})
	cl.granted = h.p.granted(s.ID)
	defer close(cl.ended)
	return h.p.Run(context.WithValue(ctx, sshClientKey{}, cl), s, c)
}

// ofParent is ctx for the Run of a child with cl, a client that watches the one of
// its parent, served under pctx. For what is no SSH connection it is ctx: a front of
// its own ends the writes of a child itself.
func (cl *sshClient) ofParent(ctx, pctx context.Context) context.Context {
	cl.parent, _ = pctx.Value(sshClientKey{}).(*sshClient)
	if cl.parent == nil {
		return ctx
	}
	cl.grace = cl.parent.grace
	return context.WithValue(ctx, sshClientKey{}, cl)
}

// watchClient watches the client of the session served under ctx from the end
// of ctx on; a session of another front has none.
func watchClient(ctx context.Context) {
	if cl, _ := ctx.Value(sshClientKey{}).(*sshClient); cl != nil {
		cl.cause = func() error { return context.Cause(ctx) }
		context.AfterFunc(ctx, func() { cl.watch(context.Cause(ctx)) })
	}
}

// watch gives the client up when a call waits for it a grace after the session ended
// with cause. A fifth of the grace before, it closes the channel: a client answers
// that once it took what is on its way, x/crypto at once, OpenSSH only when its own
// output is drained, so not behind a paused pager. A session that needed the grace for
// itself makes its calls later: a client has a fifth of the grace for each of those
// too. A child has no channel of its own, so its parent loses the one they share.
func (cl *sshClient) watch(cause error) {
	client := cmp.Or(cl.parent, cl)
	answer := cl.grace / 5
	t := time.NewTimer(cl.grace - answer)
	defer t.Stop()
	told := false // the look before found a call and closed the channel
	for look := 1; ; look++ {
		select {
		case <-cl.ended:
			return
		case <-t.C:
		}
		waits := client.calls.Load() > 0
		if waits && !told && client.ch != nil {
			go func() { _ = client.ch.Close() }() // it may wait too
		}
		if waits && (told || look == 2) {
			client.giveUp(clientCutOff(cause))
			return
		}
		told = waits
		t.Reset(answer)
	}
}

// giveUp ends the wait of every call for the client; taken: the access is gone.
func (cl *sshClient) giveUp(taken bool) {
	cl.once.Do(func() {
		cl.taken = taken
		close(cl.left)
	})
}

// do runs f, a call that may wait for the client, and reports whether it is over;
// false: the client was given up. f goes on then, so it must use nothing that
// belongs to the caller; tooLate, nil for nothing, runs after it.
func (cl *sshClient) do(f, tooLate func()) bool {
	if closed(cl.left) {
		return false
	}
	done := make(chan struct{})
	var over atomic.Bool // set by the first of the two: f returned, nobody waits for it
	go func() {
		f()
		if over.Swap(true) {
			if tooLate != nil {
				tooLate()
			}
			cl.conn.returned(cl)
		}
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-cl.left:
	}
	if over.Swap(true) {
		<-done
		return true
	}
	cl.conn.leave(cl)
	return false
}

// wait is do of a call that keeps the session from ending.
func (cl *sshClient) wait(f func() error) error {
	cl.calls.Add(1)
	defer cl.calls.Add(-1)
	var err error
	if !cl.do(func() { err = f() }, nil) {
		return io.ErrClosedPipe
	}
	return err
}
