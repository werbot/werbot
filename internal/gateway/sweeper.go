package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/connector/site/presets"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

const (
	sweepEvery  = 5 * time.Second  // idle timeout and max duration checks
	reevalEvery = 60 * time.Second // re-evaluation of every session (schedules)
)

// causeSupport ends a session with the support access of its user (activeSessions.add).
const causeSupport endCause = "support_access"

// causeOverflow ends a session whose channel was shed: the gateway holds too much input that
// nobody read, and drops that of the session.
const causeOverflow endCause = "input_overflow"

// End reasons set by the sweeper.
const (
	causeIdle    endCause = "idle_timeout"
	causeMax     endCause = "max_duration"
	causeRevoked endCause = "access_revoked"
)

// accessTaken reports whether cause ended a session because its access is gone: revoked
// or over, over with the support access, terminated (by an administrator, the server or a
// gate), not to be confirmed in a strict organization or by a removed gateway, or without
// its recording. A session whose input was dropped counts as one: nothing more of it may
// reach the target. An end cause that is not listed here takes the access too. A session that
// ended by itself or whose client left has none; who signs out keeps the access.
func accessTaken(cause error) bool {
	c, ok := errors.AsType[endCause](cause)
	if !ok {
		return false
	}
	switch c {
	case causeIdle, causeMax, causeShutdown, causeInternal, causeLost, ErrLogout, EndReasonFilterFailed:
		return false
	}
	return true
}

// sweep ends sessions past their idle timeout or max duration, and every session
// of a strict organization whose policy is stale, every sweepEvery. It
// re-evaluates access: every session on a new snapshot, at the next grant or lock
// expiration and every reevalEvery, in between those still allowed on an older
// snapshot (opened while one arrived). Long commands are checked one by one in between,
// so nothing else waits for them. It runs until ctx ends.
func (p *Pipeline) sweep(ctx context.Context) {
	tick := time.NewTicker(sweepEvery)
	defer tick.Stop()
	expiry := time.NewTimer(0)
	defer expiry.Stop()
	p.armExpiry(expiry, time.Now())
	last := time.Now()
	var long []evaluation // whose commands wait for their check
	reeval := func() {
		now := time.Now()
		long = queued(long, p.reevaluate(now, true))
		p.armExpiry(expiry, now)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-p.ctl.PolicyChanged():
			reeval()
		case <-expiry.C:
			reeval()
		case <-tick.C:
			now := time.Now()
			p.active.expire(now)
			p.checkStale(now)
			all := now.Sub(last) >= reevalEvery
			if all {
				last = now
			}
			if rest := p.reevaluate(now, all); all || len(long) == 0 {
				long = queued(long, rest)
			}
		case <-due(long):
			p.check(long[0])
			long = long[1:]
		}
	}
}

// expire cancels the sessions past their max duration or idle timeout.
func (a *activeSessions) expire(now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, t := range a.sessions {
		switch {
		case t.max > 0 && now.Sub(t.started) >= t.max:
			a.cancelLocked(id, causeMax)
		case t.idledOut(now):
			a.cancelLocked(id, causeIdle)
		}
	}
}

// idledOut reports whether t has passed its idle limit at now; a held session has not.
func (t *tracked) idledOut(now time.Time) bool {
	return t.idle > 0 && t.held == 0 && t.c.idleFor(now) >= t.idle
}

// evaluation is one session to re-evaluate, copied out of activeSessions so the
// PDP runs without its lock.
type evaluation struct {
	id   uuid.UUID
	req  AccessRequest
	kind Kind
	host string

	accessEnds time.Time // of the support access, as in tracked; read by granted
}

// reevaluate asks the current policy again for every session (all) or for those
// allowed on an older snapshot; a refused one ends with access_revoked. A session with a
// long command ends here when what does not depend on the command is refused. The others
// are returned for check and keep their older version until then.
func (p *Pipeline) reevaluate(now time.Time, all bool) (long []evaluation) {
	pol := p.ctl.Policy()
	if pol == nil {
		return nil
	}
	for _, e := range p.active.toEvaluate(pol.Version(), all) {
		if !sqlclass.Long(e.req.Command, pol.patternBytes()) {
			p.check(e)
		} else if _, ok := recheck(pol, e.beside(), now); ok {
			long = append(long, e)
		} else {
			p.active.reevaluated(e.id, "", e.req, false, p.cfg)
		}
	}
	return long
}

// stillAllowed asks the current policy again for the session id, just opened,
// when it was allowed on an older snapshot: the server may let its start wait.
// A later snapshot finds the session tracked, so the sweeper ends it. The error is why the
// session ended, by this answer or meanwhile, or ErrBusy: its long command got no place.
// The sweeper takes none: a running session does not end because others are busy.
func (p *Pipeline) stillAllowed(ctx context.Context, id uuid.UUID) error {
	e, version := p.active.evaluationOf(id)
	pol := p.ctl.Policy()
	if version == pol.Version() {
		return nil
	}
	placed := sqlclass.CheckLong(ctx, e.req.User.ID.String(), e.req.Command, pol.patternBytes(), func() { p.check(e) }) // reads the policy after the wait
	if cause := p.active.causeOf(id); cause != nil || placed {
		return cause
	}
	return ErrBusy
}

// evaluationOf is the evaluation of the opened session id and the policy version
// it was last allowed on.
func (a *activeSessions) evaluationOf(id uuid.UUID) (e evaluation, version string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.sessions[id] // added by Open
	return t.evaluation(id), t.version
}

func (t *tracked) evaluation(id uuid.UUID) evaluation {
	return evaluation{id: id, req: t.req, kind: t.kind, host: t.host, accessEnds: t.accessEnds}
}

func (a *activeSessions) toEvaluate(version string, all bool) []evaluation {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []evaluation
	for id, t := range a.sessions {
		if all || t.version != version {
			out = append(out, t.evaluation(id))
		}
	}
	return out
}

// reevaluated stores an allowed request with the resource's limits, or ends the session.
func (a *activeSessions) reevaluated(id uuid.UUID, version string, req AccessRequest, ok bool, cfg Config) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t := a.sessions[id]
	switch {
	case t == nil: // ended meanwhile
	case !ok:
		a.cancelLocked(id, causeRevoked)
	default:
		t.req, t.version = req, version
		t.idle, t.max = limits(req.Resource, t.kind, cfg)
	}
}

// recheck is the Open decision against pol: the resource by id (a rename keeps a
// terminal or exec session; a stream or datagram session opened by the old name
// fails the target check and ends with access_revoked) with the preset the
// session runs by, the membership and teams of the user (when the snapshot
// lists them) with the application role the session sends in a header and what
// else its connector started it with (SessionInputs), the stream or datagram
// target and the PDP at now, for the connection and then for the command of the
// session.
func recheck(pol *Policy, e evaluation, now time.Time) (AccessRequest, bool) {
	req := e.req
	res, ok := pol.resourceByID(req.Resource.ID)
	if !ok || !samePreset(req.Resource.Config, res.Config) {
		return req, false
	}
	req.Resource, req.Time = res, now
	if req.User, ok = pol.withTeams(req.User); !ok || !sameHeaderRole(e.req, req) || !sameInputs(e.req, req) {
		return req, false
	}
	if !targetAllowed(res, e) {
		return req, false
	}
	allow, _ := pol.Authorize(connectOf(req))
	return req, allow && commandAllowed(pol, req, e.kind) && forwardAllowed(pol, req)
}

// samePreset reports whether two configs of a resource name the same preset. A
// connector takes the rules of the preset (classes, masked fields) when the
// session starts, while the policy follows the snapshot: a session must not go
// on with the rules of one preset under the policy of another.
func samePreset(a, b []byte) bool {
	return bytes.Equal(a, b) || presetOf(a) == presetOf(b)
}

// presetOf is the preset a connector config (protojson) names; "" for none and
// for a type without presets.
func presetOf(config []byte) string {
	var c struct {
		Preset string `json:"preset"`
	}
	_ = json.Unmarshal(config, &c) // the server validated it; the connector refuses a config it cannot read
	return c.Preset
}

// sameHeaderRole reports whether the user of a session has the application role
// in now that they had in was. A connector puts it into the headers of a site
// when the session starts. Only a change of the teams or the config of a site
// is read.
func sameHeaderRole(was, now AccessRequest) bool {
	return now.Resource.Type != site.TypeName ||
		slices.Equal(was.User.TeamIDs, now.User.TeamIDs) && bytes.Equal(was.Resource.Config, now.Resource.Config) ||
		headerRole(was) == headerRole(now)
}

// headerRole is the application role of the user of r on a site whose preset
// signs in by headers; "" for none and for any other preset (a JWT is renewed
// with the role of the time).
func headerRole(r AccessRequest) string {
	var c sitev1.Config
	if protojson.Unmarshal(r.Resource.Config, &c) != nil { // no session starts on such a config
		return ""
	}
	p, _ := site.PresetOf(&c)
	if p.SSOMode != presets.ModeHeader {
		return ""
	}
	return site.AppRole(&c, p, r.User.TeamIDs)
}

// limits are the idle timeout and max duration of a kind of session on r; an
// http session without an idle timeout of its resource idles out after HTTPIdleTimeout.
func limits(r Resource, kind Kind, cfg Config) (idle, maxDur time.Duration) {
	idle, maxDur = r.IdleTimeout, r.MaxDuration
	if idle == 0 {
		idle = cfg.IdleTimeout
		if kind == KindHTTP {
			idle = HTTPIdleTimeout
		}
	}
	if maxDur == 0 {
		maxDur = cfg.MaxDuration
	}
	return idle, maxDur
}
