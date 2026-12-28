package gateway

import (
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/connector"
)

// ready is a channel that never makes anybody wait.
var ready = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// due is ready while a session of long waits for check.
func due(long []evaluation) <-chan struct{} {
	if len(long) == 0 {
		return nil
	}
	return ready
}

// queued is fresh in the order of old, the sessions that still wait for check, with the
// others behind them: each has its turn, however often a new snapshot comes.
func queued(old, fresh []evaluation) []evaluation {
	place := make(map[uuid.UUID]int, len(old))
	for i, e := range old {
		place[e.id] = i - len(old) // below 0, the place of the others
	}
	slices.SortStableFunc(fresh, func(a, b evaluation) int { return place[a.id] - place[b.id] })
	return fresh
}

// beside is e without its command. recheck then decides what does not depend on it: the
// connection, and the shell of a terminal.
func (e evaluation) beside() evaluation {
	e.req = connectOf(e.req)
	if e.kind == KindTerminal {
		typ, _ := connector.Lookup(e.req.Resource.Type)
		e.req.Action, _ = typ.ShellAction()
	}
	return e
}

// check asks the current policy again for the session of e, with its command.
func (p *Pipeline) check(e evaluation) {
	pol := p.ctl.Policy()
	req, ok := recheck(pol, e, time.Now())
	p.active.reevaluated(e.id, pol.Version(), req, ok, p.cfg)
}
