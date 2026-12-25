package gateway

import "time"

// drain refuses new sessions, waits up to timeout for the running ones, cancels the
// rest with gateway_shutdown and waits for their Run, then for the fronts that still
// tell a client how its session ended; both waits together take up to flushTimeout.
// Then it stops the pipeline, which closes the connections. The ends are in the
// spool by then; serve waits for delivery.
func (p *Pipeline) drain(timeout time.Duration) {
	defer p.stopNow()
	p.active.startDrain()
	ended := waitFor(p.active.idle(), timeout)
	deadline := time.Now().Add(p.flushTimeout)
	if !ended {
		p.active.cancelAll(causeShutdown)
		if !waitFor(p.active.idle(), p.flushTimeout) {
			p.log.Error("drain: sessions did not end after cancel", "session_ids", p.active.ids())
			return
		}
	}
	if !waitFor(p.active.frontsIdle(), time.Until(deadline)) {
		p.log.Warn("drain: a client did not take the end of its session in time")
	}
}

// waitFor reports whether ch closed within d.
func waitFor(ch <-chan struct{}, d time.Duration) bool {
	select { // an already closed ch wins over a zero d
	case <-ch:
		return true
	default:
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
		return true
	case <-t.C:
		return false
	}
}

// closed reports whether c is closed.
func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// front marks a front busy until done is called: from before it opens a session
// until it wrote the outcome (exit status, refusal, close reason) to the client.
// The slot of the session is free before that; drain waits for both.
func (a *activeSessions) front() (done func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.fronts.add()
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.fronts.done()
	}
}

// frontsIdle is closed once no front is busy.
func (a *activeSessions) frontsIdle() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.fronts.idle()
}

// closedCh is returned by idle when nothing is counted.
var closedCh = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// tally counts what a drain waits for; its owner locks it.
type tally struct {
	n    int
	zero chan struct{} // closed when n drops to 0; nil while 0
}

func (t *tally) add() {
	if t.n == 0 {
		t.zero = make(chan struct{})
	}
	t.n++
}

func (t *tally) done() {
	t.n--
	if t.n == 0 {
		close(t.zero)
		t.zero = nil
	}
}

// idle is closed once the count is 0.
func (t *tally) idle() <-chan struct{} {
	if t.zero == nil {
		return closedCh
	}
	return t.zero
}
