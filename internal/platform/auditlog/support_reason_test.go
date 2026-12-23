package auditlog_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// access is an access of user to org as admin that began and ended so long ago.
func (e supportEnv) access(t *testing.T, org, user uuid.UUID, began, ended string) (request uuid.UUID) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), `INSERT INTO support_access_request (org_id, requested_by, requester_name, requester_email,
			reason, role, duration, status, decided_at, started_at, expires_at, created_at)
		SELECT $1, id, 'Old', email, 'A session does not start', 'admin', '1 hour', 'ended', now() - $3::interval, now() - $3::interval,
			now() - $4::interval, now() - $3::interval FROM users WHERE id = $2 RETURNING id`, org, user, began, ended).Scan(&request))
	return request
}

// leave removes user from a.
func (e supportEnv) leave(t *testing.T, user uuid.UUID) {
	t.Helper()
	tag, err := e.sys.Exec(t.Context(), "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", e.a.ID, user)
	require.NoError(t, err)
	require.EqualValues(t, 1, tag.RowsAffected())
}

// TestMarkOnlyWhileAccessWasTheReason: a regular member who had support access once
// has no mark, by whichever way it is looked up; the person whose access has just
// ended has one.
func TestMarkOnlyWhileAccessWasTheReason(t *testing.T) {
	e := newSupportEnv(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	e.access(t, e.a.ID, e.a.Admin, "300 days", "299 days")
	e.access(t, e.b.ID, e.b.Admin, "300 days", "299 days")
	session := e.session(t, e.a.ID, e.a.Admin, nil)
	member := principal.With(t.Context(), principal.Principal{UserID: e.a.Admin, OrgID: e.a.ID, Role: principal.RoleAdmin})
	byGateway := auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.a.Admin, ActorKind: "gateway"}
	byPerson := auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.a.Admin, ActorKind: "user"}
	ofSession := auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.a.Admin, ActorKind: "gateway", TargetType: "session", TargetID: session.String()}
	check := func(when string) {
		t.Helper()
		assert.Empty(t, e.write(member, t, byPerson), "principal, %s", when)
		assert.Empty(t, e.inOrg(t, byGateway), "actor, %s", when)
		assert.Empty(t, e.inOrg(t, byPerson), "actor without a principal, %s", when)
		assert.Empty(t, e.inOrg(t, ofSession), "session, %s", when)
	}
	check("member")
	counted := count(t, e.sys, "SELECT count(*) FROM usage_daily WHERE org_id = $1 AND subject_id = $2", e.a.ID, e.a.Admin)
	assert.Equal(t, 1, counted, "a regular member counts")

	e.leave(t, e.a.Admin)
	check("former member")

	// Controls: the access is the reason, or was until just now.
	support := auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "gateway"}
	assert.Equal(t, e.request.String(), e.inOrg(t, support)["support_request_id"])
	dbtest.EndSupport(t, e.pool, e.request)
	assert.Equal(t, e.request.String(), e.inOrg(t, support)["support_request_id"])
}

// TestLeaveAfterRecentAccess: the principal of a regular member who has just left
// decides, even if their support access ended a minute ago.
func TestLeaveAfterRecentAccess(t *testing.T) {
	e := newSupportEnv(t)
	recent := e.access(t, e.a.ID, e.a.Admin, "30 minutes", "1 minute")
	ctx := principal.With(t.Context(), principal.Principal{UserID: e.a.Admin, OrgID: e.a.ID, Role: principal.RoleAdmin})
	e.leave(t, e.a.Admin)
	ev := auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.a.Admin, ActorKind: "user"}
	assert.Empty(t, e.write(ctx, t, ev))
	assert.Equal(t, recent.String(), e.inOrg(t, ev)["support_request_id"], "control: nobody says who they are")
}

// TestPrincipalDecidesOnlyForItself: a principal without a request speaks for its own
// person. The event of another person, of a session of support, or of an agent, whose
// principal does not say it, is looked up.
func TestPrincipalDecidesOnlyForItself(t *testing.T) {
	e := newSupportEnv(t)
	dbtest.GrantSupport(t, e.pool, e.request)
	own := e.session(t, e.a.ID, e.user, &e.request)
	agent := uuid.New()
	as := func(p principal.Principal) context.Context { return principal.With(t.Context(), p) }
	owner := as(principal.Principal{UserID: e.a.Owner, OrgID: e.a.ID})
	want := e.request.String()
	assert.Equal(t, want, e.write(owner, t, auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "user"})["support_request_id"], "another person")
	assert.Equal(t, want, e.write(owner, t, auditlog.Event{OrgID: &e.a.ID, ActorKind: "system", TargetType: "session", TargetID: own.String()})["support_request_id"], "a session")
	assert.Equal(t, want, e.write(as(principal.Principal{UserID: e.user, OrgID: e.a.ID, AgentID: &agent, RunID: &agent}), t,
		auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.user, ActorKind: "user"})["support_request_id"], "an agent")
	assert.Empty(t, e.write(owner, t, auditlog.Event{OrgID: &e.a.ID, ActorUserID: &e.a.Owner, ActorKind: "user", TargetType: "session", TargetID: own.String()}), "the owner")
}

// TestLateEventHasLatestAccess: a report that names no session belongs to the access
// that ended last. An access that ended more than a day ago is not the reason any more.
func TestLateEventHasLatestAccess(t *testing.T) {
	e := newSupportEnv(t)
	other := e.user
	ev := auditlog.Event{OrgID: &e.a.ID, ActorUserID: &other, ActorKind: "gateway"}
	e.access(t, e.a.ID, other, "25 hours 30 minutes", "24 hours 30 minutes")
	assert.Empty(t, e.inOrg(t, ev), "more than a day")
	last := e.access(t, e.a.ID, other, "2 hours", "90 minutes")
	first := e.access(t, e.a.ID, other, "4 hours", "3 hours")
	e.access(t, e.b.ID, other, "1 hour", "1 minute")
	require.NotEqual(t, first, last)
	assert.Equal(t, last.String(), e.inOrg(t, ev)["support_request_id"])
	require.NoError(t, dbx.System(t.Context(), e.pool, dbx.ReasonSetup, func(tx pgx.Tx) error {
		_, err := tx.Exec(t.Context(), "DELETE FROM support_access_request WHERE id = $1", last)
		return err
	}))
	assert.Equal(t, first.String(), e.inOrg(t, ev)["support_request_id"], "control: the other one counts too")
}
