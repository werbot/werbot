package gateway

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"unicode/utf8"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	sdkgw "github.com/werbot/werbot/sdk/gateway"
)

// maxCommandReason bounds the reason of a moderator's command, in characters
// (ModeratorCommand.reason).
const maxCommandReason = 256

// errBadCommand refuses a moderator command that is not pause, resume or
// terminate, or whose reason is too long; errNotModerator one of a
// moderator that left; errNotModeratable a session that is unknown or
// ended, has no gate, or is the moderator's own.
var (
	errBadCommand     = errors.New("invalid moderator command")
	errNotModerator   = errors.New("not a moderator of the session")
	errNotModeratable = errors.New("session cannot be moderated")
)

// moderatorConn is a moderator of a gated session: its events (as an
// observer's, plus querylog lines and Control events), its commands to the
// session's gates and its leave, which is idempotent. Events closes when
// the session ends.
type moderatorConn struct {
	Events  <-chan ObserveEvent
	Command func(c *gatewayv1.ModeratorCommand) error
	Leave   func()
}

// gated binds g to the tracked session id: from now on it can be moderated.
func (a *activeSessions) gated(id uuid.UUID, g *gateRun) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t := a.sessions[id]; t != nil {
		t.gate, g.rec = g, t.rec
	}
}

// Moderate joins u as a moderator of the gated session sessionID:
// errNotModeratable when it is unknown or ended, has no gate, or is u's own
// session; errObserverLimit when maxObservers moderate it.
func (a *activeSessions) Moderate(sessionID uuid.UUID, u User) (moderatorConn, error) {
	a.mu.Lock()
	t := a.sessions[sessionID]
	var g *gateRun
	if t != nil && t.req.User.ID != u.ID {
		g = t.gate
	}
	a.mu.Unlock()
	if g == nil {
		return moderatorConn{}, errNotModeratable
	}
	return g.join(u)
}

// join adds u as a moderator: it gets the window of a terminal, the state,
// then what every moderator gets; the gates get joined.
func (g *gateRun) join(u User) (moderatorConn, error) {
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		return moderatorConn{}, errNotModeratable
	}
	if len(g.mods) >= maxObservers {
		g.mu.Unlock()
		return moderatorConn{}, errObserverLimit
	}
	ch := make(chan ObserveEvent, observerBuffer)
	if o, ok := g.rec.(*observedSink); ok {
		ch <- ObserveEvent{Window: o.window()}
	}
	ch <- ObserveEvent{Control: &gatewayv1.ModeratorCommand{Type: "state", State: g.stateLocked(), Moderators: int32(len(g.mods)) + 1}} //nolint:gosec // a few moderators
	if g.mods == nil {
		g.mods = map[chan ObserveEvent]User{}
	}
	g.mods[ch] = u
	if tap := g.tap(); tap != nil {
		tap.Store(g)
	}
	g.notifyLocked("joined", u.Login, "")
	g.mu.Unlock()
	_ = g.send(g.ctx, sdkgw.GateEvent{Type: sdkgw.GateJoined, UserID: u.ID, Login: u.Login})

	var left atomic.Bool
	var once sync.Once
	return moderatorConn{
		Events: ch,
		Command: func(c *gatewayv1.ModeratorCommand) error {
			if left.Load() {
				return errNotModerator
			}
			if !slices.Contains([]string{sdkgw.GatePause, sdkgw.GateResume, sdkgw.GateTerminate}, c.GetType()) ||
				!utf8.ValidString(c.GetReason()) || utf8.RuneCountInString(c.GetReason()) > maxCommandReason {
				return errBadCommand
			}
			return g.send(g.ctx, sdkgw.GateEvent{Type: c.GetType(), UserID: u.ID, Login: u.Login, Reason: c.GetReason()})
		},
		Leave: func() { once.Do(func() { left.Store(true); g.leave(ch, u) }) },
	}, nil
}

// leave removes the moderator of ch; the gates get left.
func (g *gateRun) leave(ch chan ObserveEvent, u User) {
	g.mu.Lock()
	if _, ok := g.mods[ch]; !ok { // the session ended
		g.mu.Unlock()
		return
	}
	delete(g.mods, ch)
	close(ch)
	if tap := g.tap(); tap != nil && len(g.mods) == 0 {
		tap.Store(nil)
	}
	g.notifyLocked("left", u.Login, "")
	g.mu.Unlock()
	_ = g.send(g.ctx, sdkgw.GateEvent{Type: sdkgw.GateLeft, UserID: u.ID, Login: u.Login})
}

// closeModeratorsLocked ends every moderator at the end of the session.
func (g *gateRun) closeModeratorsLocked() {
	for ch := range g.mods {
		close(ch)
	}
	g.mods = nil
	if tap := g.tap(); tap != nil {
		tap.Store(nil)
	}
}

// tap is where the session's recording hands moderators its output or
// querylog lines; nil: none, the moderators get only Control events.
func (g *gateRun) tap() *atomic.Pointer[gateRun] {
	switch r := g.rec.(type) {
	case *observedSink:
		return &r.mods
	case *queryCounter:
		return &r.mods
	}
	return nil
}

// notifyLocked tells every moderator what happened (typ) with the full
// state, user the moderator it concerns.
func (g *gateRun) notifyLocked(typ, user, reason string) {
	if len(g.mods) == 0 {
		return
	}
	g.toModeratorsLocked(ObserveEvent{Control: &gatewayv1.ModeratorCommand{Type: typ, User: user, Reason: reason,
		State: g.stateLocked(), Moderators: int32(len(g.mods))}}) //nolint:gosec // a few moderators
}

// stateLocked is the session's state: waiting until every gate started it,
// then running or paused.
func (g *gateRun) stateLocked() string {
	switch {
	case !g.started:
		return "waiting"
	case slices.Contains(g.paused, true):
		return "paused"
	}
	return "running"
}

// toModerators hands ev to every moderator with room for it; a moderator
// that falls behind loses it.
func (g *gateRun) toModerators(ev ObserveEvent) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.toModeratorsLocked(ev)
}

func (g *gateRun) toModeratorsLocked(ev ObserveEvent) {
	for ch := range g.mods {
		select {
		case ch <- ev:
		default:
		}
	}
}
