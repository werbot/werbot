package modules

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

const entryReason = "The gateway pool is offline"

// factor gives user the second factor that an entry needs.
func (r *orgsRig) factor(t *testing.T, user uuid.UUID) {
	t.Helper()
	r.exec(t, "INSERT INTO totp_secret (user_id, ciphertext, key_id, confirmed_at) VALUES ($1, 'x', 'x', now()) ON CONFLICT DO NOTHING", user)
}

// memberships counts those of user in the child.
func (r *orgsRig) memberships(t *testing.T, user uuid.UUID) int {
	t.Helper()
	return r.count(t, "SELECT count(*) FROM membership WHERE org_id = $1 AND user_id = $2 AND role = 'admin' AND support_request_id IS NOT NULL", r.c.ID, user)
}

// TestOrgsEnter: the owner of the child decides whether an entry waits or starts at once;
// the parent sees who entered.
func TestOrgsEnter(t *testing.T) {
	r := newOrgsRig(t)
	r.factor(t, r.a.Admin)
	r.factor(t, r.a.Owner)
	entered := func(user uuid.UUID, role, setting string) (active bool) {
		t.Helper()
		r.exec(t, "UPDATE org_setting SET msp_access = $2 WHERE org_id = $1", r.c.ID, setting)
		since := r.now(t)
		request, active, err := r.orgs.Enter(asUser(t, r.a, user, role), r.c.ID, entryReason, time.Hour)
		require.NoError(t, err)
		assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM support_access_request WHERE id = $1 AND org_id = $2 AND requested_by = $3 AND msp_name = $4 AND role = 'admin'",
			request, r.c.ID, user, r.a.Name))
		inParent := r.events(t, r.a.ID, since)
		require.Len(t, inParent, 1)
		assert.Equal(t, orgEvent{"msp.child.enter", r.c.ID.String(), clientAddress, user, map[string]any{"child_id": r.c.ID.String(), "name": r.c.Name,
			"request_id": request.String(), "mode": setting, "duration": "1h0m0s"}}, inParent[0])
		assert.NotEmpty(t, r.events(t, r.c.ID, since), "the owners of the child see it")
		assert.NotEmpty(t, r.events(t, uuid.Nil, since))
		return active
	}
	assert.False(t, entered(r.a.Admin, principal.RoleAdmin, "approval"))
	assert.Zero(t, r.memberships(t, r.a.Admin))
	assert.True(t, entered(r.a.Owner, principal.RoleOwner, "standing"))
	assert.Equal(t, 1, r.memberships(t, r.a.Owner))
	r.untouched(t)
}

// TestOrgsEnterBoundSession: a session bound to an identity provider learns the way out
// before anything is counted or written; the same person passes with another session.
func TestOrgsEnterBoundSession(t *testing.T) {
	r := newOrgsRig(t)
	r.factor(t, r.a.Admin)
	p := principal.Principal{UserID: r.a.Admin, OrgID: r.a.ID, Role: principal.RoleAdmin, IdPBound: true}
	ofA, ofC, counted := dbtest.Rows(t, r.pool, r.a.ID), dbtest.Rows(t, r.pool, r.c.ID), r.count(t, "SELECT count(*) FROM rate_limit")
	for _, child := range []uuid.UUID{r.c.ID, r.d.ID} {
		_, _, err := r.orgs.Enter(principal.With(t.Context(), p), child, entryReason, time.Hour)
		refusal(t, err, connect.CodeFailedPrecondition, "this session is bound to the identity provider of your organization: have the organization verify the domain of your email "+
			"and sign in again, or sign in with a password and a second factor if the organization allows it", "bound")
	}
	assert.Equal(t, ofA, dbtest.Rows(t, r.pool, r.a.ID))
	assert.Equal(t, ofC, dbtest.Rows(t, r.pool, r.c.ID))
	assert.Equal(t, counted, r.count(t, "SELECT count(*) FROM rate_limit"))
	assert.Empty(t, r.mails.Sent())
	p.IdPBound = false
	_, _, err := r.orgs.Enter(principal.With(t.Context(), p), r.c.ID, entryReason, time.Hour)
	require.NoError(t, err)
	r.untouched(t)
}

// TestOrgsEnterRefusals: the refusals of an entry keep their codes and texts.
func TestOrgsEnterRefusals(t *testing.T) {
	r := newOrgsRig(t)
	enter := func(reason string, d time.Duration) error {
		_, _, err := r.orgs.Enter(r.admin(t), r.c.ID, reason, d)
		return err
	}
	refusal(t, enter(entryReason, time.Hour), connect.CodeFailedPrecondition, "mfa factor required for support access", "no second factor")
	r.factor(t, r.a.Admin)
	refusal(t, enter("short", time.Hour), connect.CodeInvalidArgument, "reason must have 10 to 1000 characters", "reason")
	refusal(t, enter(entryReason, time.Minute), connect.CodeInvalidArgument, "duration must be from", "duration")
	require.NoError(t, enter(entryReason, time.Hour))
	refusal(t, enter(entryReason, time.Hour), connect.CodeAlreadyExists, "support request already open", "twice")
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM support_access_request WHERE org_id = $1 AND requested_by = $2", r.c.ID, r.a.Admin))
	assert.Equal(t, 1, r.count(t, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'msp.child.enter'", r.a.ID))
	r.untouched(t)
}
