package gateway

import (
	"cmp"
	"context"
	"fmt"
	"io"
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
// what each decided, the pause they hold and the events for them.
type gateRun struct {
	ctx      context.Context
	cancel   context.CancelFunc
	waitable bool
	decided  chan struct{}          // closed once every gate decided or one refused
	changed  chan struct{}          // a decision or the wait text changed (await); 1 buffered
	events   []chan sdkgw.GateEvent // by gate; closed by stop
	done     []chan struct{}        // by gate; closed when its Admit returned
	sendMu   sync.RWMutex           // sends hold it to read, stop to close events
	pz       pauser
	end      func(cause error)       // ends the session (activeSessions.cancel)
	holdIdle func() (release func()) // holds the session's idle limit
	rec      RecordingSink           // the session's recording (gated); nil: not tracked

	mu        sync.Mutex
	state     []gateState
	paused    []bool
	reason    string    // of the last pause
	unhold    func()    // releases the idle hold of a pause; nil: none
	term      io.Writer // the terminal the pause texts go to; nil: none yet
	waitText  string    // the last Wait
	started   bool      // every gate started
	refused   error     // the first refusal before the start; no *GateError when the client had left
	endCause  endCause  // the end a gate gave the started session
	closeLine string    // what its terminal reads for it
	closed    bool      // decided is closed
	stopped   bool
	mods      map[chan ObserveEvent]User // the moderators present (moderate.go)
}

func newGateRun(ctx context.Context, n int, waitable bool) *gateRun {
	gctx, cancel := context.WithCancel(ctx)
	g := &gateRun{ctx: gctx, cancel: cancel, waitable: waitable, decided: make(chan struct{}), changed: make(chan struct{}, 1),
		state: make([]gateState, n), paused: make([]bool, n)}
	for range n {
		g.events, g.done = append(g.events, make(chan sdkgw.GateEvent, 16)), append(g.done, make(chan struct{}))
	}
	return g
}

func (g *gateRun) start(i int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refused != nil {
		return
	}
	g.state[i] = gateStarted
	was := g.started
	g.started = !slices.ContainsFunc(g.state, func(s gateState) bool { return s != gateStarted })
	if g.started && !was {
		g.notifyLocked("started", "", "")
	}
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
	g.notifyLocked("waiting", "", "")
	g.check()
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
	if g.ctx.Err() != nil { // the client left first: no refusal of a gate, and no start either
		err = context.Cause(g.ctx)
	}
	g.refused = err
	g.decide()
}

// terminate refuses a session that has not started with reason and ends
// a started one "terminated".
func (g *gateRun) terminate(reason string) {
	reason = cmp.Or(reason, gateFailedText)
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.started {
		g.refuseLocked(&GateError{Text: reason})
		return
	}
	g.endLocked("terminated", reason)
}

// endLocked ends the started session with cause, once; its terminal reads
// "Session closed: <text>".
func (g *gateRun) endLocked(cause endCause, text string) {
	if g.endCause != "" {
		return
	}
	g.endCause, g.closeLine = cause, "Session closed: "+text
	go g.end(cause) // activeSessions.cancel takes its own lock
}

// closeText is the gate's close text of a session that ended with reason,
// "" when no gate ended it; nil has none.
func (g *gateRun) closeText(reason string) string {
	if g == nil {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if string(g.endCause) != reason {
		return ""
	}
	return g.closeLine
}

// returned is the end of the Admit of gate i: an error, or a return before
// it started, refuses a session that has not started; an error ends a
// started one "error". A gate that returned hears no more events.
func (g *gateRun) returned(i int, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	close(g.done[i])
	switch {
	case g.started && err != nil:
		g.endLocked("error", gateFailedText)
	case err != nil || g.state[i] != gateStarted:
		g.refuseLocked(&GateError{Text: gateFailedText})
	}
}

// check closes decided once every gate decided and tells await.
func (g *gateRun) check() {
	if !slices.Contains(g.state, gateUndecided) {
		g.decide()
	}
	select {
	case g.changed <- struct{}{}:
	default:
	}
}

func (g *gateRun) decide() {
	if !g.closed {
		g.closed = true
		close(g.decided)
	}
	select {
	case g.changed <- struct{}{}:
	default:
	}
}

func (g *gateRun) refusal() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refused
}

// stop ends the gates' context, their events and the idle hold of a
// pause, once; nil does nothing.
func (g *gateRun) stop() {
	if g == nil {
		return
	}
	g.cancel() // first: a blocked send returns, so sendMu frees
	g.sendMu.Lock()
	defer g.sendMu.Unlock()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return
	}
	g.stopped = true
	for _, ch := range g.events {
		close(ch)
	}
	g.closeModeratorsLocked()
	if g.unhold != nil {
		g.unhold()
		g.unhold = nil
	}
	if ch := g.pz.ch.Swap(nil); ch != nil { // what the pause holds goes on
		close(*ch)
	}
}

// run calls the Admit of gate i; a panic is an error. failed logs an error.
func (g *gateRun) run(i int, gt Gate, s sdkgw.Session, failed func(error)) {
	err := callAdmit(g.ctx, gt, s, gateCtl{g: g, i: i})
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
	sdkgw.Implemented
	g *gateRun
	i int
}

func (c gateCtl) Wait(msg string)                { c.g.wait(c.i, msg) }
func (c gateCtl) Start()                         { c.g.start(c.i) }
func (c gateCtl) Pause(reason string)            { c.g.pause(c.i, true, reason) }
func (c gateCtl) Resume()                        { c.g.pause(c.i, false, "") }
func (c gateCtl) Terminate(reason string)        { c.g.terminate(reason) }
func (c gateCtl) CanWait() bool                  { return c.g.waitable }
func (c gateCtl) Events() <-chan sdkgw.GateEvent { return c.g.events[c.i] }
