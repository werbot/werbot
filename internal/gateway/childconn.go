package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
)

// childConn is the connector Run serves a child with: it hands the session to
// the caller of Child and waits for its end.
type childConn struct {
	typ    string           // the resource type of the parent
	touch  func()           // marks the child active
	opened chan childOpened // takes one value
	ended  chan error       // takes one value, from end
}

// childOpened is a child as its caller gets it.
type childOpened struct {
	ctx context.Context
	s   *Session
}

func (c *childConn) Type() string { return c.typ }
func (*childConn) Kinds() []Kind  { return []Kind{KindExec, KindTerminal} }

// Serve ends with the error of end. A child that is cut (ctx) has answerGrace
// for that; without it the child ends all the same.
func (c *childConn) Serve(ctx context.Context, s *Session) error {
	own, cut := context.WithCancelCause(context.WithoutCancel(ctx))
	cctx := childContext{Context: own, run: ctx, cut: cut}
	context.AfterFunc(ctx, cctx.follow) // Run ends ctx in any case
	view, over := childView(ctx, s)
	defer over() // before Run flushes the mask and the filter
	c.opened <- childOpened{WithActivity(cctx, c.touch), view}
	select {
	case err := <-c.ended:
		return err
	case <-ctx.Done():
	}
	select {
	case err := <-c.ended:
		return err
	case <-time.After(answerGrace):
		return nil
	}
}

// childContext is the context a child has for its caller: it ends with run, the context
// of Run, but not because the child was served. Its Done follows on a goroutine of its
// own, and dialWithin breaks the connections of the child on another one. So Err, and
// with it context.Cause, asks run itself: a caller that sees its connection break finds
// out that the session ended, whichever goroutine was first, and does not blame the
// target.
type childContext struct {
	context.Context
	run context.Context
	cut context.CancelCauseFunc // of Context
}

func (c childContext) Err() error {
	c.follow()
	return c.Context.Err()
}

// follow ends c if run has ended early.
func (c childContext) follow() {
	if cause := context.Cause(c.run); cause != nil && !errors.Is(cause, errServed) {
		c.cut(cause)
	}
}

// childView is s for the caller: its streams are recorded, on top of what Run
// wrapped them in, and refuse once ctx or the child is over; it has no
// credential. over waits for a write that still runs.
func childView(ctx context.Context, s *Session) (view *Session, over func()) {
	view = &Session{ID: s.ID, Kind: s.Kind, Front: s.Front, User: s.User, Resource: s.Resource, ClientIP: s.ClientIP, Target: s.Target,
		Command: s.Command, Dial: s.Dial, Recording: s.Recording, Metrics: s.Metrics, Restrictions: s.Restrictions}
	in := &childInput{ctx: ctx, rec: s.Recording}
	var outs []*lockedStream
	record := func(w io.Writer) io.Writer {
		out := &lockedStream{w: childOutput{ctx: ctx, tee: tee{w: w, rec: s.Recording}}}
		outs = append(outs, out)
		return out
	}
	if t := s.Terminal; t != nil {
		in.r = t.ReadWriter
		view.Terminal = &Terminal{ReadWriter: readWriter{in, record(t.ReadWriter)}, Command: t.Command, Window: t.Window, SetExitStatus: t.SetExitStatus}
	} else {
		in.r = s.Exec.Stdin
		view.Exec = &Exec{Command: s.Exec.Command, Stdin: in, Stdout: record(s.Exec.Stdout), Stderr: record(s.Exec.Stderr), SetExitStatus: s.Exec.SetExitStatus}
	}
	return view, func() {
		in.close()
		for _, out := range outs {
			out.close()
		}
	}
}

// childOutput records what it writes to the client; nothing passes once ctx is
// over, which a recording that fails ends: not even what it failed on.
type childOutput struct {
	tee
	ctx context.Context
}

func (o childOutput) Write(p []byte) (int, error) {
	if o.ctx.Err() != nil {
		return 0, context.Cause(o.ctx)
	}
	o.rec.Output(p)
	if o.ctx.Err() != nil {
		return 0, context.Cause(o.ctx)
	}
	return o.w.Write(p)
}

func (childOutput) Close() error { return nil }

// childInput records what the client sends before the caller has it; what comes
// once the child is over is dropped.
type childInput struct {
	r    io.Reader
	rec  RecordingSink
	ctx  context.Context
	mu   sync.Mutex // orders the last Input before the recording closes
	over bool
}

func (i *childInput) Read(p []byte) (int, error) {
	n, err := i.r.Read(p)
	i.mu.Lock()
	defer i.mu.Unlock()
	switch {
	case i.over:
		return 0, io.ErrClosedPipe
	case i.ctx.Err() != nil:
		return 0, context.Cause(i.ctx)
	case n > 0:
		i.rec.Input(p[:n])
		if i.ctx.Err() != nil { // the recording failed on it
			return 0, context.Cause(i.ctx)
		}
	}
	return n, err
}

func (i *childInput) close() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.over = true
}

// attach gives the child s the client side of r.
func (s *Session) attach(r ChildRequest) {
	in, out := cmp.Or(r.Stdin, io.Reader(strings.NewReader(""))), containedWriter{cmp.Or(r.Stdout, io.Discard)}
	noStatus := func(int) {} // trackOutcome keeps it for the end of the session
	if r.Kind == KindTerminal {
		s.Terminal = &Terminal{ReadWriter: readWriter{in, out}, Command: r.Command, Window: r.Window, SetExitStatus: noStatus}
		return
	}
	s.Exec = &Exec{Command: r.Command, Stdin: in, Stdout: out, Stderr: containedWriter{cmp.Or(r.Stderr, io.Discard)}, SetExitStatus: noStatus}
}

// containedWriter makes a panic of the caller's writer an error: the pipeline
// writes to it too, on a goroutine of its own, where nothing would recover it.
type containedWriter struct{ io.Writer }

func (c containedWriter) Write(p []byte) (n int, err error) {
	defer func() {
		if v := recover(); v != nil {
			n, err = 0, fmt.Errorf("child output panicked: %v", v)
		}
	}()
	return c.Writer.Write(p)
}
