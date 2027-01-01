package access_test

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// TestApprovalsGetStatusAndGrantsUntil: Get fills the ticket, reason, URL,
// title, the policy and the end of the live grants (nil when none).
func TestApprovalsGetStatusAndGrantsUntil(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	pol := f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	_, err := pool.Exec(bg, "UPDATE users SET login = 'alice' WHERE id = $1", f.MemberID)
	require.NoError(t, err)
	ap := svc.Approvals()
	a, err := svc.CreateRequest(bg, f.Principal(f.MemberID),
		access.CreateRequestInput{ResourceID: &f.ResourceID, Duration: 2 * time.Hour, Reason: "deploy", Ticket: "OPS-12"})
	require.NoError(t, err)

	got, err := ap.Get(orgOf(f), a.ID)
	require.NoError(t, err)
	assert.Equal(t, sdk.ApprovalPending, got.Status)
	assert.Equal(t, "OPS-12", got.Ticket)
	assert.Equal(t, "deploy", got.Reason)
	assert.Equal(t, "https://werbot.test/activity/requests?id="+a.ID.String(), got.URL)
	assert.Equal(t, "alice requests access to web", got.Title)
	assert.Equal(t, []uuid.UUID{pol}, got.PolicyIDs)
	assert.Nil(t, got.GrantsUntil, "pending: no grants")

	_, err = svc.Decide(bg, f.Principal(f.OwnerID), a.ID, true, "")
	require.NoError(t, err)
	got, err = ap.Get(orgOf(f), a.ID)
	require.NoError(t, err)
	assert.Equal(t, sdk.ApprovalApproved, got.Status)
	require.NotNil(t, got.GrantsUntil)
	assert.WithinDuration(t, time.Now().Add(2*time.Hour), *got.GrantsUntil, 5*time.Second)

	var grant uuid.UUID
	require.NoError(t, pool.QueryRow(bg, "SELECT id FROM access_grant WHERE approval_id = $1", a.ID).Scan(&grant))
	require.NoError(t, svc.RevokeGrant(bg, f.Principal(f.OwnerID), grant, "done"))
	got, err = ap.Get(orgOf(f), a.ID)
	require.NoError(t, err)
	assert.Nil(t, got.GrantsUntil, "a revoked grant is not live")

	t.Run("selector and command", func(t *testing.T) {
		f.ApprovalPolicy(t, pool, "labels", access.ModeManual, `{"labels": {"env": "prod"}}`, allUsers, noOne)
		dbtest.Resource(t, pool, f.OrgID, "db", map[string]string{"env": "prod"})
		sel, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{Selector: map[string]string{"env": "prod"}, Reason: "x"})
		require.NoError(t, err)
		got, err := ap.Get(orgOf(f), sel.ID)
		require.NoError(t, err)
		assert.Equal(t, "alice requests access to env=prod", got.Title)
		assert.Empty(t, got.Ticket)

		cmd, err := svc.RequestCommandApproval(bg, commandInput(f))
		require.NoError(t, err)
		got, err = ap.Get(orgOf(f), cmd.ID)
		require.NoError(t, err)
		assert.Equal(t, "command", got.Kind)
		assert.Empty(t, got.Title, "a title only for access requests")
		assert.Equal(t, "https://werbot.test/activity/requests?id="+cmd.ID.String(), got.URL)
	})
}

// liveGrants counts the unrevoked grants of approval id.
func liveGrants(t *testing.T, id uuid.UUID, svc *access.Service, f dbtest.Fixture) int {
	t.Helper()
	gs, err := svc.ListGrants(bg, f.Principal(f.OwnerID), access.GrantFilter{Active: true})
	require.NoError(t, err)
	n := 0
	for _, g := range gs {
		if g.ApprovalID != nil && *g.ApprovalID == id {
			n++
		}
	}
	return n
}

// TestRevokeGrantsByApproval: RevokeGrants ends every live grant of the
// approval, audits each as the system with its reason and source, rebuilds
// the snapshot; a repeat revokes nothing and writes nothing; bad input
// revokes nothing.
func TestRevokeGrantsByApproval(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	dbtest.Resource(t, pool, f.OrgID, "db", map[string]string{"env": "prod"})
	dbtest.Resource(t, pool, f.OrgID, "cache", map[string]string{"env": "prod"})
	f.ApprovalPolicy(t, pool, "prod", access.ModeAuto, `{"labels": {"env": "prod"}}`, allUsers, noOne)
	a, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{Selector: map[string]string{"env": "prod"}, Reason: "x"})
	require.NoError(t, err)
	other := f.Grant(t, pool, f.MemberID, f.ResourceID, time.Hour)
	ap := svc.Approvals()
	require.Equal(t, 2, liveGrants(t, a.ID, svc, f), "positive control: two live grants")

	for name, in := range map[string][2]string{
		"long reason":   {strings.Repeat("r", 1025), "itsm"},
		"empty source":  {"x", ""},
		"upper source":  {"x", "ITSM"},
		"long source":   {"x", strings.Repeat("s", 17)},
		"source digits": {"x", "itsm2"},
	} {
		_, err := ap.RevokeGrants(orgOf(f), a.ID, in[0], in[1])
		require.ErrorIs(t, err, sdk.ErrInvalidArgument, name)
		assert.Equal(t, 2, liveGrants(t, a.ID, svc, f), "%s: nothing revoked", name)
	}

	changed := listenOnce(t, pool, "werbot_org_changed")
	n, err := ap.RevokeGrants(orgOf(f), a.ID, "ticket OPS-12 closed", "itsm")
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.Zero(t, liveGrants(t, a.ID, svc, f))
	assert.NotEmpty(t, <-changed, "the snapshot is rebuilt")
	var events, matching int
	require.NoError(t, pool.QueryRow(bg, `SELECT count(*), count(*) FILTER (WHERE actor_kind = 'system' AND actor_user_id IS NULL
		AND data->>'source' = 'itsm' AND data->>'reason' = 'ticket OPS-12 closed' AND data->>'approval_id' = $1
		AND data->>'user_id' = $2 AND data ? 'resource_id')
		FROM audit_event WHERE action = 'access.grant.revoke'`, a.ID.String(), f.MemberID.String()).Scan(&events, &matching))
	assert.Equal(t, 2, events)
	assert.Equal(t, 2, matching)

	n, err = ap.RevokeGrants(orgOf(f), a.ID, "again", "itsm")
	require.NoError(t, err)
	assert.Zero(t, n, "a repeat revokes nothing")
	assert.Equal(t, []string{"access.request.create", "access.request.approve", "access.grant.create", "access.grant.create",
		"access.grant.revoke", "access.grant.revoke"}, dbtest.AuditActions(t, pool), "a repeat writes no event")
	var revoked bool
	require.NoError(t, pool.QueryRow(bg, "SELECT revoked_at IS NOT NULL FROM access_grant WHERE id = $1", other).Scan(&revoked))
	assert.False(t, revoked, "a grant of another approval stays")

	_, err = ap.RevokeGrants(orgOf(f), uuid.New(), "x", "itsm")
	assert.ErrorIs(t, err, sdk.ErrNotFound)
}

// TestRevokeGrantsOtherOrg: an approval of another organization is not
// found and its grants stay.
func TestRevokeGrantsOtherOrg(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeAuto, onResource(f.ResourceID), allUsers, noOne)
	a, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x"})
	require.NoError(t, err)
	b := dbtest.Seed(t, pool)
	require.Equal(t, 1, liveGrants(t, a.ID, svc, f), "positive control: a live grant")

	_, err = svc.RevokeApprovalGrants(bg, b.OrgID, a.ID, "x", "itsm")
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.Equal(t, 1, liveGrants(t, a.ID, svc, f), "grants of the other organization stay")

	n, err := svc.RevokeApprovalGrants(bg, f.OrgID, a.ID, "x", "itsm")
	require.NoError(t, err, "control: its own organization revokes")
	assert.Equal(t, 1, n)
}

// expire moves the end of grant id into the past.
func expire(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(bg, "UPDATE access_grant SET expires_at = now() - interval '1 second' WHERE id = $1", id)
	require.NoError(t, err)
}

// TestRevokeGrantsSkipsExpired: an expired grant of the approval is not
// counted, not revoked and gets no audit event; Get of an approval whose
// grants all expired has no GrantsUntil.
func TestRevokeGrantsSkipsExpired(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	dbtest.Resource(t, pool, f.OrgID, "db", map[string]string{"env": "prod"})
	dbtest.Resource(t, pool, f.OrgID, "cache", map[string]string{"env": "prod"})
	f.ApprovalPolicy(t, pool, "prod", access.ModeAuto, `{"labels": {"env": "prod"}}`, allUsers, noOne)
	a, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{Selector: map[string]string{"env": "prod"}, Reason: "x"})
	require.NoError(t, err)
	var ids []uuid.UUID
	rows, err := pool.Query(bg, "SELECT id FROM access_grant WHERE approval_id = $1 ORDER BY id", a.ID)
	require.NoError(t, err)
	for rows.Next() {
		var id uuid.UUID
		require.NoError(t, rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(t, rows.Err())
	require.Len(t, ids, 2)
	ap := svc.Approvals()
	got, err := ap.Get(orgOf(f), a.ID)
	require.NoError(t, err)
	require.NotNil(t, got.GrantsUntil, "positive control: live grants have an end")

	expire(t, pool, ids[0])
	n, err := ap.RevokeGrants(orgOf(f), a.ID, "ticket closed", "itsm")
	require.NoError(t, err)
	assert.Equal(t, 1, n, "only the live grant counts")
	var revoked [2]bool
	require.NoError(t, pool.QueryRow(bg, `SELECT (SELECT revoked_at IS NOT NULL FROM access_grant WHERE id = $1),
		(SELECT revoked_at IS NOT NULL FROM access_grant WHERE id = $2)`, ids[0], ids[1]).Scan(&revoked[0], &revoked[1]))
	assert.Equal(t, [2]bool{false, true}, revoked, "the expired grant stays as it was")
	var events, onExpired int
	require.NoError(t, pool.QueryRow(bg, `SELECT count(*), count(*) FILTER (WHERE target_id = $1)
		FROM audit_event WHERE action = 'access.grant.revoke'`, ids[0].String()).Scan(&events, &onExpired))
	assert.Equal(t, 1, events)
	assert.Zero(t, onExpired, "no event for the expired grant")

	b, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{Selector: map[string]string{"env": "prod"}, Reason: "x"})
	require.NoError(t, err)
	got, err = ap.Get(orgOf(f), b.ID)
	require.NoError(t, err)
	require.NotNil(t, got.GrantsUntil, "positive control: live grants have an end")
	_, err = pool.Exec(bg, "UPDATE access_grant SET expires_at = now() - interval '1 second' WHERE approval_id = $1", b.ID)
	require.NoError(t, err)
	got, err = ap.Get(orgOf(f), b.ID)
	require.NoError(t, err)
	assert.Nil(t, got.GrantsUntil, "expired grants only: no end")
}
