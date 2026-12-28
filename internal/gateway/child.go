package gateway

import (
	"cmp"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
)

// maxChildTarget is the max_bytes of StartSessionRequest.target.
const maxChildTarget = 300

// Refusals of a child session, beside those of Open; the client may read them.
var (
	// ErrParentEnded: the session it would belong to is over, or the server no
	// longer has it open.
	ErrParentEnded = errors.New("parent session has ended")
	// ErrChildUnsupported: the server is older than child sessions (tunnelClient.StartSession).
	ErrChildUnsupported = errors.New("the server does not support child sessions, upgrade it")
)

// ChildRequest is a command that a connector runs for a request of its session.
// A nil Stdin is empty, a nil Stdout or Stderr drops what it gets.
type ChildRequest struct {
	Kind            Kind   // KindExec, or KindTerminal for one with a TTY
	Target, Command string // for the record: where it runs, cut to 300 bytes, and what; the rules read Command
	// Approval is what the approvers read and a granted approval is matched by: the
	// command and where it runs, with what a client wrote escaped; "": Command.
	Approval string
	Window   Window // KindTerminal: the initial size; zero is 80x24 in the recording
	// The client's side; a terminal has no Stderr. The pipeline writes to it too,
	// until end returns. A write must return soon after the context of the child
	// ended: the caller then closes the connection under it.
	Stdin          io.Reader
	Stdout, Stderr io.Writer
}

// ChildOpener opens a recorded session under the one that has it, with the
// checks of any other session (Open) and before a byte of its streams moves; an
// error means that the command must not run. The caller runs the command on the
// Exec or Terminal of the session it returns: they record, count, mask and
// filter, and refuse once the child is over. Window changes go to its
// Recording.Resize. It has no credential: that stays with the parent.
//
// The context ends when the child is cut: terminated, idle, access lost, its
// recording failed, the parent over or ctx done. The text of its cause is the
// end reason; for ErrStaleHeld the client reads HeldText. The pipeline tells that
// only a terminal. The caller then stops the command and calls end; a child nobody
// ends is over soon after. end(err), called after the last read and write,
// returns once the held output is written, the end is on its way to the server
// and the recording is closed. It does not end the context, but for a child that is
// cut meanwhile, because its filter or its recording failed on the held output: the
// context has its cause then, before end returns, and the client did not get the
// output. Calling it again does nothing.
//
// The text of an error is for the log: it carries what the server and the network
// said. A caller tells its client by errors.Is: ErrParentEnded,
// ErrChildUnsupported, ErrMFARequired, ErrHeld and ErrNotReady, ErrBusy and
// ErrSpoolMax (busy too), ErrTooManySessions, ErrModuleUnavailable, ErrUnsupportedKind,
// ErrUnsupportedType, ErrShellDenied, ErrAgentLimit, ErrAgentRunNotActive,
// ErrApprovalDenied, ErrApprovalTimeout, ErrTooManyApprovals,
// ErrFilterUnsupported and ErrFilterFailed; the text of a *GateError
// (ErrGateDenied) is for the client. Everything else, ErrDenied among it, is a
// denied access. A child cut before it opened is the cause of its context.
type ChildOpener func(ctx context.Context, r ChildRequest) (_ context.Context, child *Session, end func(err error), _ error)

// parentRef is what a child takes from its parent: its id and the request it is
// allowed on now; and ChildRequest.Approval.
type parentRef struct {
	id       uuid.UUID
	req      AccessRequest
	approval string
}

// approval is ChildRequest.Approval of a child; "" for any other session.
func (r OpenRequest) approval() string {
	if r.parent == nil {
		return ""
	}
	return r.parent.approval
}

// withChildren gives an http or stream session its Child while it is served
// under ctx. The returned func ends the children still open and waits for their
// ends and recordings, which come before those of s.
func (p *Pipeline) withChildren(ctx context.Context, s *Session) (end func()) {
	if s.Kind != KindHTTP && s.Kind != KindStream {
		return func() {}
	}
	set := &childSet{}
	s.Child = func(rctx context.Context, r ChildRequest) (context.Context, *Session, func(error), error) {
		return p.openChild(rctx, ctx, s, set, r)
	}
	return func() {
		if !set.close(inflightWait) {
			p.log.Error("session: children did not end with their session", "session_id", s.ID)
		}
	}
}

// openChild is the Child of parent, which is served under pctx: Open and Run on
// a connector that hands the session to the caller.
func (p *Pipeline) openChild(ctx, pctx context.Context, parent *Session, set *childSet, r ChildRequest) (context.Context, *Session, func(error), error) {
	if r.Kind != KindExec && r.Kind != KindTerminal {
		return nil, nil, nil, ErrUnsupportedKind
	}
	if !set.enter() {
		return nil, nil, nil, ErrParentEnded
	}
	cctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stopRequest, stopParent := endWith(ctx, cancel), endWith(pctx, cancel)
	release := p.active.hold(parent.ID)
	over := func() {
		stopRequest()
		stopParent()
		cancel(nil)
		release()
		set.leave()
	}
	s, err := p.Open(cctx, p.childRequest(parent, r))
	if err != nil {
		if errors.Is(err, context.Canceled) { // cut while it waited for its approvers
			err = cmp.Or(context.Cause(cctx), err)
		}
		over()
		return nil, nil, nil, err
	}
	s.Secret, s.prior = parent.Secret, parent.prior // what its output and errors must not show; the caller never gets it
	s.attach(r)
	c := &childConn{typ: s.Resource.Type, touch: p.active.countersOf(s.ID).touch, opened: make(chan childOpened, 1), ended: make(chan error, 1)}
	done := make(chan struct{})
	var runErr error // read after done
	go func() {
		defer close(done)
		defer over()
		runErr = p.Run((&sshClient{ended: done}).ofParent(cctx, pctx), s, c)
	}()
	select {
	case o := <-c.opened:
		var once sync.Once
		return o.ctx, o.s, func(err error) {
			once.Do(func() { c.ended <- err })
			<-done
			if s.cut {
				<-o.ctx.Done() // it follows the context of Run on a goroutine of its own
			}
		}, nil
	case <-done: // it waited for a gate, which refused it or was cut short
		var refused error
		if s.gate != nil {
			refused = s.gate.refusal()
		}
		return nil, nil, nil, cmp.Or(refused, runErr, context.Cause(cctx))
	}
}

// endWith cancels a child with the cause of ctx, the context of its parent or of
// the request it belongs to. That the parent was served is no reason of a child.
func endWith(ctx context.Context, cancel context.CancelCauseFunc) (stop func() bool) {
	return context.AfterFunc(ctx, func() {
		cause := context.Cause(ctx)
		if errors.Is(cause, errServed) {
			cause = context.Canceled
		}
		cancel(cause)
	})
}

// parentRequest is the request session id is allowed on now, its second factor
// with the age it has at now: Open measured it when the session opened. An
// unknown age stays one.
func (a *activeSessions) parentRequest(id uuid.UUID, now time.Time) AccessRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.sessions[id]
	if t == nil {
		return AccessRequest{}
	}
	req := t.req
	if req.MFAAgeSeconds >= 0 {
		req.MFAAgeSeconds += max(0, int64(now.Sub(t.started)/time.Second))
	}
	return req
}

// childRequest is the Open of a child: the user of parent as it is known now,
// with the sign-in and second factor of parent. That it waits for its approvers is
// told on its error output, or on the output of a terminal.
func (p *Pipeline) childRequest(parent *Session, r ChildRequest) OpenRequest {
	req := p.active.parentRequest(parent.ID, p.now())
	u := req.User
	u.AuthAt, u.MFAAgeSeconds, u.MFAMethod = parent.start.AuthAt, req.MFAAgeSeconds, req.MFAMethod
	notice := r.Stderr
	if r.Kind == KindTerminal {
		notice = r.Stdout
	}
	return OpenRequest{Front: parent.Front, Transport: parent.start.Transport, ClientIP: parent.ClientIP,
		Kind: r.Kind, Resource: parent.Resource.Name, Target: TruncateUTF8(r.Target, maxChildTarget), Command: r.Command, Window: r.Window, Notice: notice,
		Handshake: &Handshake{User: u, At: p.now()}, parent: &parentRef{id: parent.ID, req: req, approval: r.Approval}}
}

// childStartErr maps a StartSession error of a child: the server has no open
// parent, or it is older than child sessions. Anything else is startErr.
func childStartErr(err error) error {
	ce, ok := errors.AsType[*connect.Error](err)
	switch {
	case errors.Is(err, ErrChildUnsupported):
		return err
	case ok && ce.Code() == connect.CodeNotFound && strings.Contains(ce.Message(), "parent session not found"):
		return ErrParentEnded
	}
	return startErr(err)
}

// childSet are the open children of a session, which waits for them.
type childSet struct {
	mu   sync.Mutex
	open int
	idle chan struct{} // set by close, closed once open is 0
}

// enter counts a child in; false once the session ends.
func (c *childSet) enter() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.idle != nil {
		return false
	}
	c.open++
	return true
}

func (c *childSet) leave() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.open--; c.open == 0 && c.idle != nil {
		close(c.idle)
	}
}

// close lets no child in and reports whether the open ones ended within d.
func (c *childSet) close(d time.Duration) bool {
	c.mu.Lock()
	c.idle = make(chan struct{})
	if c.open == 0 {
		close(c.idle)
	}
	c.mu.Unlock()
	return waitFor(c.idle, d)
}
