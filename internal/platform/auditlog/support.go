package auditlog

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/principal"
)

// sessionSQL and actorSQL look up the request of an event whose request nobody
// names: %[1]s is the organization, %[2]s the session or the actor. The session
// outlives the access. An actor has the request of the membership, else the last
// access if it ended within a day: a request or a report of a gateway that was
// under way then. Only a day, because a regular member who leaves later is no
// member either.
//
// The nil UUID ends the search without a mark: the session or the membership is
// that of a regular member, whose access at another time must not count.
const (
	sessionSQL = `(SELECT coalesce(s.support_request_id, '00000000-0000-0000-0000-000000000000') FROM session s
		WHERE s.org_id = %[1]s::uuid AND s.id = %[2]s::uuid)`
	actorSQL = `(SELECT coalesce(m.support_request_id, '00000000-0000-0000-0000-000000000000') FROM membership m
		WHERE m.org_id = %[1]s::uuid AND m.user_id = %[2]s::uuid),
	(SELECT r.id FROM support_access_request r
		WHERE r.org_id = %[1]s::uuid AND r.requested_by = %[2]s::uuid AND r.started_at IS NOT NULL
			AND r.expires_at > now() - interval '1 day'
		ORDER BY r.started_at DESC LIMIT 1)`
)

// markSQL is what the lookups add to the data of an event: a JSON object with the
// first request they find, {} without one; "" without a lookup. The placeholder of
// the session or of the actor is empty when it is not looked up. A lookup without a
// value is left out and not passed as NULL: PostgreSQL would plan the statement
// anew for every event.
func markSQL(org, session, actor string) string {
	var lookups []string
	if session != "" {
		lookups = append(lookups, fmt.Sprintf(sessionSQL, org, session))
	}
	if actor != "" {
		lookups = append(lookups, fmt.Sprintf(actorSQL, org, actor))
	}
	if len(lookups) == 0 {
		return ""
	}
	return " || jsonb_strip_nulls(jsonb_build_object('" + SupportKey + "', nullif(coalesce(" +
		strings.Join(lookups, ", ") + "), '00000000-0000-0000-0000-000000000000')))"
}

// principalOf is the principal of ctx in the organization of e, else the zero one.
func principalOf(ctx context.Context, e Event) principal.Principal {
	if p, _ := principal.From(ctx); e.OrgID != nil && p.OrgID == *e.OrgID {
		return p
	}
	return principal.Principal{}
}

// lookups tells what decides whether support caused e, when neither e nor p names
// the request: the session e is about, and its actor. The principal of a regular
// member settles it for the person themselves. That of an agent does not: /mcp does
// not know whether the sponsor is support.
func lookups(e Event, p principal.Principal) (session *uuid.UUID, actor bool) {
	if e.OrgID == nil || e.SupportRequestID != nil {
		return nil, false
	}
	regular := e.ActorUserID != nil && p.UserID == *e.ActorUserID && !p.IsAgent()
	return sessionOf(e), e.ActorUserID != nil && !regular
}

// sessionOf is the session an event of a gateway or the system is about: its
// target or data.session_id. nil without one, and for an event of a person,
// who may act on the session of somebody else.
func sessionOf(e Event) *uuid.UUID {
	if e.ActorKind == "user" {
		return nil
	}
	v := e.Data["session_id"]
	if e.TargetType == "session" {
		v = e.TargetID
	}
	id, err := uuid.Parse(fmt.Sprint(v))
	if err != nil {
		return nil
	}
	return &id
}
