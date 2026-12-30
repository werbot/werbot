package gateway

import "github.com/google/uuid"

// An agent's stream session (a run's warm db_query, http_request or MCP
// session) and its http session (a run token on the https front) keep the
// output filter and gates they opened with, and they live while the run calls
// them: a module rule changed during the run would never reach them. So such a
// warm session ends with access_revoked once the module parts its open read are
// no longer the current ones, and the run's next call opens a new session on
// the new rules. A person's session, and an agent's exec, keeps the rules it
// started with.

// staleParts reports whether t is an agent's warm session that opened on
// module parts other than sum.
func (t *tracked) staleParts(sum [32]byte) bool {
	return (t.kind == KindStream || t.kind == KindHTTP) && t.req.User.Agent != nil && t.parts != sum
}

// closeOnNewParts ends every agent's warm session that opened on module
// parts other than sum.
func (a *activeSessions) closeOnNewParts(sum [32]byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	n := 0
	for id, t := range a.sessions {
		if t.staleParts(sum) {
			a.cancelLocked(id, causeRevoked)
			n++
		}
	}
	a.logRulesChanged(n)
}

// track adds t as session id, then ends it when it is an agent's warm
// session whose module parts changed while it opened: closeOnNewParts of that
// snapshot ran before the add and did not see it.
func (p *Pipeline) track(id uuid.UUID, t *tracked) {
	p.active.add(id, t)
	p.active.closeStale(id, p.cfg.Runtime.newPartsSum()) // read after the add: a later snapshot's closeOnNewParts sees the session
}

// closeStale ends session id when it is an agent's warm session that opened on
// module parts other than sum.
func (a *activeSessions) closeStale(id uuid.UUID, sum [32]byte) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if t := a.sessions[id]; t != nil && t.staleParts(sum) {
		a.cancelLocked(id, causeRevoked)
		a.logRulesChanged(1)
	}
}

// logRulesChanged logs n sessions ended because module rules changed, so
// logs tell them from a revoked access, which ends with the same reason;
// n = 0 logs nothing. a.mu is held.
func (a *activeSessions) logRulesChanged(n int) {
	if n > 0 {
		a.log.Info("session: agent sessions closed", "count", n, "reason", "module rules changed", "end_reason", string(causeRevoked))
	}
}
