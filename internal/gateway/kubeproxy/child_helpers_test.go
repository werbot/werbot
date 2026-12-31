package kubeproxy_test

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// children opens the child sessions of a test with the contract of
// gateway.ChildOpener: streams that record what passes and refuse once the child is
// cut, an end that waits for a write that still runs. The pipeline itself cannot be
// built outside of its package.
type children struct {
	err      error                                                   // of every open
	restrict gateway.Restrictions                                    // of the child
	idle     time.Duration                                           // 0: no limit
	fail     int                                                     // the recording of each fails with this event; 0: never
	lost     error                                                   // why the streams refuse then; nil: the recording
	atEnd    error                                                   // cuts each while it ends: its held output is lost
	forget   bool                                                    // what is recorded: a test measures the heap
	late     bool                                                    // the contexts end without telling by Done
	opening  func(ctx context.Context, r gateway.ChildRequest) error // nil: nothing waits

	mu   sync.Mutex
	list []*child
}

// child is one child session.
type child struct {
	req gateway.ChildRequest
	id  uuid.UUID
	ctx context.Context
	cut context.CancelCauseFunc // with an end reason

	mu       sync.Mutex
	events   []string // of the recording: "o:", "i:" and "r:"
	forget   bool
	fail     int
	lost     error // why the streams refuse, once the recording failed
	why      error // of lost
	exit     *int
	endErr   error
	idles    *time.Timer
	ended    chan struct{}
	writeMu  sync.Mutex // held while a write waits for the client
	finished bool
}

// reason is the end reason of a child, as the pipeline gives it.
type reason string

func (r reason) Error() string { return string(r) }

// lateContext is a context that has ended before its Done tells: that comes on a
// goroutine of its own, here never.
type lateContext struct{ context.Context }

func (lateContext) Done() <-chan struct{} { return nil }

func (c *children) open(ctx context.Context, r gateway.ChildRequest) (context.Context, *gateway.Session, func(error), error) {
	if c.opening != nil {
		if err := c.opening(ctx, r); err != nil {
			return nil, nil, nil, err
		}
	}
	if c.err != nil {
		return nil, nil, nil, c.err
	}
	k := &child{req: r, id: uuid.New(), forget: c.forget, fail: c.fail, why: cmp.Or[error](c.lost, reason("recording_unavailable")), ended: make(chan struct{})}
	cctx, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })
	touch := func() {}
	if c.idle > 0 {
		k.idles = time.AfterFunc(c.idle, func() { cancel(reason("idle_timeout")) })
		touch = func() { k.idles.Reset(c.idle) }
	}
	k.ctx, k.cut = gateway.WithActivity(cctx, touch), cancel
	if c.late {
		k.ctx = lateContext{k.ctx}
	}
	c.mu.Lock()
	c.list = append(c.list, k)
	c.mu.Unlock()
	s := &gateway.Session{ID: k.id, Kind: r.Kind, Recording: childSink{RecordingSink: gateway.NopRecording(k.id, 0, 0, ""), c: k}, Restrictions: c.restrict}
	in, out := childIn{k, r.Stdin}, childOut{k, r.Stdout}
	exit := func(code int) { k.mu.Lock(); defer k.mu.Unlock(); k.exit = &code }
	if r.Kind == gateway.KindTerminal {
		s.Terminal = &gateway.Terminal{ReadWriter: struct {
			io.Reader
			io.Writer
		}{in, out}, SetExitStatus: exit}
	} else {
		s.Exec = &gateway.Exec{Stdin: in, Stdout: out, Stderr: childOut{k, r.Stderr}, SetExitStatus: exit}
	}
	return k.ctx, s, func(err error) {
		k.writeMu.Lock() // a write that still waits
		defer k.writeMu.Unlock()
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.finished {
			return
		}
		k.finished, k.endErr = true, err
		if c.atEnd != nil {
			cancel(c.atEnd)
		}
		stop()
		if k.idles != nil {
			k.idles.Stop()
		}
		close(k.ended)
	}, nil
}

// record keeps ev; a recording that fails cuts the child.
func (k *child) record(ev string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.finished {
		return io.ErrClosedPipe
	}
	if k.ctx.Err() != nil {
		return context.Cause(k.ctx)
	}
	if k.lost != nil {
		return k.lost
	}
	if k.forget {
		return nil
	}
	k.events = append(k.events, ev)
	if len(k.events) == k.fail { // the streams refuse a moment before the context ends
		k.lost = k.why
		time.AfterFunc(50*time.Millisecond, func() { k.cut(k.lost) })
	}
	return k.lost
}

type childIn struct {
	c *child
	r io.Reader
}

func (i childIn) Read(p []byte) (int, error) {
	if i.r == nil {
		return 0, io.EOF
	}
	n, err := i.r.Read(p)
	if n > 0 {
		if err := i.c.record("i:" + string(p[:n])); err != nil {
			return 0, err
		}
		gateway.Touch(i.c.ctx)
	}
	return n, err
}

type childOut struct {
	c *child
	w io.Writer
}

func (o childOut) Write(p []byte) (int, error) {
	if err := o.c.record("o:" + string(p)); err != nil {
		return 0, err
	}
	if o.w == nil {
		return len(p), nil
	}
	o.c.writeMu.Lock()
	defer o.c.writeMu.Unlock()
	n, err := o.w.Write(p)
	if err == nil {
		gateway.Touch(o.c.ctx) // after the write: one that waits is no activity
	}
	return n, err
}

type childSink struct {
	gateway.RecordingSink
	c *child
}

func (s childSink) Resize(cols, rows int) { _ = s.c.record(fmt.Sprintf("r:%dx%d", cols, rows)) }

// opened are the children so far.
func (c *children) opened() []*child {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]*child(nil), c.list...)
}

// only is the one child of the test.
func (c *children) only(t testing.TB) *child {
	t.Helper()
	require.Eventually(t, func() bool { return len(c.opened()) > 0 }, 5*time.Second, time.Millisecond)
	got := c.opened()
	require.Len(t, got, 1)
	return got[0]
}

// of joins what was recorded of one kind ("o:", "i:" or "r:").
func (k *child) of(kind string) string {
	k.mu.Lock()
	defer k.mu.Unlock()
	var b bytes.Buffer
	for _, ev := range k.events {
		if rest, ok := strings.CutPrefix(ev, kind); ok {
			b.WriteString(rest)
		}
	}
	return b.String()
}

// end waits for the end of the child and gives its exit status, -1 for none, and its
// error.
func (k *child) end(t testing.TB) (exit int, err error) {
	t.Helper()
	select {
	case <-k.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the child did not end")
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.exit == nil {
		return -1, k.endErr
	}
	return *k.exit, k.endErr
}
