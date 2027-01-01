package gateway

import "time"

// drain refuses new sessions, waits up to timeout for the running ones, cancels the
// rest with gateway_shutdown and waits until they are on the disk, then for the fronts
// that still tell a client how its session ended. Then it stops the pipeline, which
// closes the connections. The ends are in the spool by then; serve waits for delivery
// until the returned time, twice flushTimeout after the cancel.
func (p *Pipeline) drain(timeout time.Duration) (limit time.Time) {
	defer p.stopNow()
	p.active.startDrain()
	ended := waitFor(p.active.idle(), timeout)
	start := time.Now()
	limit = start.Add(2 * p.flushTimeout)
	if !ended {
		p.spool.Drain()
		p.active.cancelAll(causeShutdown)
		if why := p.waitWritten(start, limit); why != "" {
			p.log.Error("drain: sessions did not end after cancel", "session_ids", p.active.ids(), "cause", why)
			p.saveStates(start) // only counts them: the time is for the sessions
			return limit
		}
	}
	// a client has flushTimeout from the cancel on; a long write leaves it a second
	wait := min(max(time.Until(start.Add(p.flushTimeout)), time.Second), time.Until(limit))
	if !waitFor(p.active.frontsIdle(), wait) {
		p.log.Warn("drain: a client did not take the end of its session in time")
	}
	p.saveStates(limit)
	return limit
}

// saveStates brings the spool up to date for an older gateway, as far as limit allows.
func (p *Pipeline) saveStates(limit time.Time) {
	if left := p.spool.SaveStates(limit); left > 0 {
		p.log.Warn("drain: no time left to write the state of recordings", "sessions", left)
	}
}

// waitWritten waits for the sessions cancelled at start until limit, as long as one of
// them ends or gets something on the disk every flushTimeout. why it gave up is empty
// when all ended.
func (p *Pipeline) waitWritten(start, limit time.Time) (why string) {
	for last := start; ; {
		if waitFor(p.active.idle(), min(time.Until(last.Add(p.flushTimeout)), time.Until(limit))) {
			return ""
		}
		if !time.Now().Before(limit) {
			return "time limit reached"
		}
		progress := p.spool.LastWrite()
		if freed := p.active.lastFreed(); freed.After(progress) {
			progress = freed
		}
		if !progress.After(last) {
			return "no progress"
		}
		last = progress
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
