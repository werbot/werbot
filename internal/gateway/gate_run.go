package gateway

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sync"

	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// gateState is where one gate of a session is.
type gateState uint8

const (
	gateUndecided gateState = iota
	gateWaiting
	gateStarted
)

// gateRun is the gates of one session: its own context for their Admit,
// what each decided, its pauses and the events for them.
type gateRun struct {
	ctx      context.Context
	cancel   context.CancelFunc
	waitable bool
	events   chan sdkgw.GateEvent // closed by stop
	decided  chan struct{}        // closed once every gate decided or one refused

	mu       sync.Mutex
	state    []gateState
	paused   []bool
	waitText string // the last Wait
	started  bool   // every gate started
	refused  error  // the first refusal before the start
	closed   bool   // decided is closed
	stopped  bool
}

func newGateRun(ctx context.Context, n int, waitable bool) *gateRun {
	gctx, cancel := context.WithCancel(ctx)
	return &gateRun{ctx: gctx, cancel: cancel, waitable: waitable, events: make(chan sdkgw.GateEvent, 16),
		decided: make(chan struct{}), state: make([]gateState, n), paused: make([]bool, n)}
}

func (g *gateRun) start(i int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refused != nil {
		return
	}
	g.state[i] = gateStarted
	g.started = !slices.ContainsFunc(g.state, func(s gateState) bool { return s != gateStarted })
	g.check()
}

// wait has s wait with msg; a session that cannot wait is refused with it.
func (g *gateRun) wait(i int, msg string) {
	if !g.waitable {
		g.refuse(&GateError{Text: msg})
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refused != nil || g.state[i] == gateStarted {
		return
	}
	g.state[i], g.waitText = gateWaiting, msg
	g.check()
}

func (g *gateRun) pause(i int, on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.paused[i] = on
}

// refuse refuses the session with err unless it started or was refused.
func (g *gateRun) refuse(err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.refuseLocked(err)
}

func (g *gateRun) refuseLocked(err error) {
	if g.started || g.refused != nil {
		return
	}
	g.refused = err
	g.decide()
}

// returned is the end of the Admit of gate i: an error, or a return before
// it started, refuses a session that has not started.
func (g *gateRun) returned(i int, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if err == nil && g.state[i] == gateStarted {
		return
	}
	g.refuseLocked(&GateError{Text: gateFailedText})
}

// check closes decided once every gate decided.
func (g *gateRun) check() {
	if !slices.Contains(g.state, gateUndecided) {
		g.decide()
	}
}

func (g *gateRun) decide() {
	if !g.closed {
		g.closed = true
		close(g.decided)
	}
}

func (g *gateRun) refusal() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refused
}

// stop ends the gates' context and their events, once; nil does nothing.
func (g *gateRun) stop() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.stopped {
		g.stopped = true
		g.cancel()
		close(g.events)
	}
}

// run calls the Admit of gate i; a panic is an error. failed logs an error.
func (g *gateRun) run(i int, gt Gate, s sdkgw.Session, failed func(error)) {
	err := callAdmit(g.ctx, gt, s, gateCtl{g, i})
	if err != nil {
		failed(err)
	}
	g.returned(i, err)
}

func callAdmit(ctx context.Context, gt Gate, s sdkgw.Session, ctl sdkgw.GateControl) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("gate panicked: %v", r)
		}
	}()
	return gt.Admit(ctx, s, ctl)
}

// gateCtl is the GateControl of gate i of a gateRun.
type gateCtl struct {
	g *gateRun
	i int
}

func (c gateCtl) Wait(msg string) { c.g.wait(c.i, msg) }
func (c gateCtl) Start()          { c.g.start(c.i) }
func (c gateCtl) Pause(string)    { c.g.pause(c.i, true) }
func (c gateCtl) Resume()         { c.g.pause(c.i, false) }
func (c gateCtl) Terminate(reason string) {
	c.g.refuse(&GateError{Text: cmp.Or(reason, gateFailedText)})
}
func (c gateCtl) CanWait() bool                  { return c.g.waitable }
func (c gateCtl) Events() <-chan sdkgw.GateEvent { return c.g.events }
