package gateway

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"slices"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// maxSessionIDs is the max_items of Heartbeat.active_session_ids; the server
// rejects a longer list. Config.MaxSessions is capped by it.
const maxSessionIDs = 10000

// earlyTTL and earlyMax bound the end causes kept for sessions not added yet.
const earlyTTL, earlyMax = time.Minute, 1024

// activeSessions holds the MaxSessions slots and the state of every opened session.
type activeSessions struct {
	mu          sync.Mutex
	gauge       *metrics.Gauge
	log         *slog.Logger
	draining    bool
	drained     chan struct{}          // closed by startDrain: approval waits end
	slots       tally                  // sessions between reserve and release
	freed       time.Time              // the last release
	people      map[uuid.UUID]*person  // who holds slots (takeFor)
	fronts      tally                  // fronts between front and its done
	sessions    map[uuid.UUID]*tracked // opened sessions
	early       map[uuid.UUID]*tracked // sessions ended before add (a terminate): only cause and when (started)
	shutdown    error                  // set by cancelAll: a later bind cancels at once
	lastOmitted int                    // ids left out of the last heartbeat; the cap warning fires when it changes
}

// person is somebody with slots: how many, and when a refusal of one more was last logged.
type person struct {
	slots  int
	logged time.Time
}

// tracked is an opened session as the sweeper and the heartbeat see it.
type tracked struct {
	cancel    context.CancelCauseFunc // nil until Run binds
	over      <-chan struct{}         // of the session context, like cancel
	cause     error                   // the first cancel before bind; bind applies it
	req       AccessRequest           // the PDP input, re-evaluated by the sweeper
	kind      Kind
	host      string   // the target host of a stream or datagram
	version   string   // the policy version req was last allowed on
	parts     [32]byte // Runtime.partsSum when the session opened
	started   time.Time
	idle, max time.Duration // 0: no limit
	// accessEnds is when the support access of the user ends (zero: a regular
	// member); access then ends the session, set by add. Neither the policy nor
	// the tunnel moves it.
	accessEnds time.Time
	access     *time.Timer
	held       int           // console checks running and children open (hold): the idle limit waits
	rec        RecordingSink // the recording Open made; an *observedSink for a terminal
	gate       *gateRun      // the session's gates (moderate.go); nil: none
	c          *counters
	sent       [4]int64 // the counters in the last heartbeat
}

func newActiveSessions(gauge *metrics.Gauge, logger *slog.Logger) *activeSessions {
	return &activeSessions{gauge: gauge, log: logger, people: map[uuid.UUID]*person{}, sessions: map[uuid.UUID]*tracked{}, early: map[uuid.UUID]*tracked{}, drained: make(chan struct{})}
}

// reserve takes a slot: ErrNotReady while draining, ErrBusy when limit are taken.
func (a *activeSessions) reserve(limit int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.draining {
		return ErrNotReady
	}
	if a.slots.n >= limit {
		return ErrBusy
	}
	a.slots.add()
	a.gauge.Set(int64(a.slots.n))
	return nil
}

// takeFor counts a reserved slot for u until release: ErrTooManySessions when u has limit
// of them, 0 is no limit. A slot is held until the end of its session is on the disk, so
// ends that wait for it count too. The log names u once a minute.
func (a *activeSessions) takeFor(u User, limit int) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.people[u.ID]
	if p == nil {
		p = &person{}
		a.people[u.ID] = p
	}
	if limit > 0 && p.slots >= limit {
		if now := time.Now(); now.Sub(p.logged) >= time.Minute {
			p.logged = now
			a.log.Warn("session: refused, the user has too many open", "user_id", u.ID, "user", u.Login, "limit", limit)
		}
		return ErrTooManySessions
	}
	p.slots++
	return nil
}

// release gives a slot back; user is whom takeFor counted it for, uuid.Nil: nobody yet.
func (a *activeSessions) release(user uuid.UUID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if p := a.people[user]; p != nil {
		if p.slots--; p.slots == 0 {
			delete(a.people, user)
		}
	}
	if a.slots.n == 0 {
		a.log.Error("session: slot released twice")
		return
	}
	a.slots.done()
	a.freed = time.Now()
	a.gauge.Set(int64(a.slots.n))
}

func (a *activeSessions) lastFreed() time.Time {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.freed
}

// startDrain makes every later reserve fail with ErrNotReady and closes drained.
func (a *activeSessions) startDrain() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.draining {
		close(a.drained)
	}
	a.draining = true
}

func (a *activeSessions) isDraining() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.draining
}

func (a *activeSessions) used() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.slots.n
}

// idle is closed once every slot is free.
func (a *activeSessions) idle() <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.slots.idle()
}

// add tracks an opened session; t.c is set when nil, t.cause to a cause keepEarly kept.
// It ends with support_access at t.accessEnds, unless another limit comes first.
func (a *activeSessions) add(id uuid.UUID, t *tracked) {
	if t.c == nil {
		t.c = newCounters(t.started)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if e := a.early[id]; e != nil && time.Since(e.started) < earlyTTL {
		t.cause = e.cause
	}
	delete(a.early, id)
	a.sessions[id] = t
	if !t.accessEnds.IsZero() {
		t.access = time.AfterFunc(time.Until(t.accessEnds), func() { a.cancel(id, causeSupport) })
	}
}

// bind stores the context of a running session with its cancel and returns its counters. A
// cancel that came before (cancel, cancelAll) is applied at once.
func (a *activeSessions) bind(ctx context.Context, id uuid.UUID, cancel context.CancelCauseFunc) *counters {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.sessions[id] // added by Open
	t.cancel, t.over = cancel, ctx.Done()
	if t.cause != nil {
		cancel(t.cause)
	}
	if a.shutdown != nil {
		cancel(a.shutdown)
	}
	return t.c
}

// cancel ends a session with cause; before bind the cause waits for it,
// before add for earlyTTL (keepEarly). The first cause wins.
func (a *activeSessions) cancel(id uuid.UUID, cause error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cancelLocked(id, cause)
}

func (a *activeSessions) cancelLocked(id uuid.UUID, cause error) {
	t := a.sessions[id]
	switch {
	case t == nil:
		a.keepEarly(id, cause)
	case t.cancel != nil:
		t.cancel(cause)
	case t.cause == nil:
		t.cause = cause
	}
}

// keepEarly keeps cause (the latest) for a session not added yet; expired causes, and
// at earlyMax the oldest, make room.
func (a *activeSessions) keepEarly(id uuid.UUID, cause error) {
	now := time.Now()
	pruneOld(a.early, func(e *tracked) time.Time { return e.started }, earlyTTL, earlyMax, now)
	a.early[id] = &tracked{cause: cause, started: now}
}

// cancelAll cancels every running session and every one bound later with cause.
func (a *activeSessions) cancelAll(cause error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.shutdown = cause
	for _, t := range a.sessions {
		if t.cancel != nil {
			t.cancel(cause)
		}
	}
}

// Terminate ends a session with reason (recorder.Options.Terminate); a
// session not added yet ends once added, within earlyTTL.
func (a *activeSessions) Terminate(sessionID uuid.UUID, reason string) {
	a.cancel(sessionID, endCause(reason))
}

// over is closed once the running session id ends; nil when it does not run.
func (a *activeSessions) over(id uuid.UUID) <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t := a.sessions[id]; t != nil {
		return t.over
	}
	return nil
}

// countersOf returns the counters of a session; nil when it is unknown.
func (a *activeSessions) countersOf(id uuid.UUID) *counters {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t := a.sessions[id]; t != nil {
		return t.c
	}
	return nil
}

// hold marks a console check or a child of session id running until release: expire
// skips its idle limit (not its max duration) meanwhile, and the release
// counts as activity. An unknown session is left alone.
func (a *activeSessions) hold(id uuid.UUID) (release func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.sessions[id]
	if t == nil {
		return func() {}
	}
	t.held++
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		t.held--
		t.c.touch()
	}
}

// done drops a finished session.
func (a *activeSessions) done(id uuid.UUID) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t := a.sessions[id]; t != nil && t.access != nil {
		t.access.Stop()
	}
	delete(a.sessions, id)
}

// ids lists the opened sessions.
func (a *activeSessions) ids() []uuid.UUID {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Collect(maps.Keys(a.sessions))
}

// noteOmitted warns when the number of ids left out of the heartbeat changes.
func (a *activeSessions) noteOmitted(n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if n != a.lastOmitted && n > 0 {
		a.log.Warn("session: heartbeat full, undelivered ends left out", "omitted", n)
	}
	a.lastOmitted = n
}

// unreachable reports a control plane outage, as opposed to a refusal.
func unreachable(err error) bool {
	if err == nil {
		return false
	}
	var ne net.Error
	code := connect.CodeOf(err)
	return code == connect.CodeUnavailable || code == connect.CodeDeadlineExceeded || errors.As(err, &ne)
}
