package access_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestRevokeMemberAccess: in the caller's transaction, every live grant of
// the member in the organization is revoked and every pending request
// canceled, each audited by the system with reason deprovision; expired
// grants, decided requests, other members and the member's grants in
// another organization stay; a second call writes nothing.
func TestRevokeMemberAccess(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	live1, live2 := f.Grant(t, pool, f.MemberID, f.ResourceID, time.Hour), f.Grant(t, pool, f.MemberID, f.ResourceID, 2*time.Hour)
	expired := f.Grant(t, pool, f.MemberID, f.ResourceID, -time.Second)
	other := f.Grant(t, pool, f.OtherMemberID, f.ResourceID, time.Hour)
	b := dbtest.Seed(t, pool)
	_, err := pool.Exec(bg, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", b.OrgID, f.MemberID)
	require.NoError(t, err)
	inB := b.Grant(t, pool, f.MemberID, b.ResourceID, time.Hour)
	open, decided, othersOpen := pending(t, svc, f, f.MemberID), pending(t, svc, f, f.MemberID), pending(t, svc, f, f.OtherMemberID)
	_, err = pool.Exec(bg, "UPDATE approval SET status = 'approved', decided_at = now() WHERE id = $1", decided.ID)
	require.NoError(t, err)
	revoked := func(id uuid.UUID) (r bool) {
		require.NoError(t, pool.QueryRow(bg, "SELECT revoked_at IS NOT NULL FROM access_grant WHERE id = $1", id).Scan(&r))
		return r
	}
	for _, id := range []uuid.UUID{live1, live2, other, inB} {
		require.False(t, revoked(id), "positive control: live before")
	}
	require.Equal(t, access.StatusPending, status(t, pool, open.ID), "positive control")
	revoke := func() error {
		return dbx.InOrg(bg, pool, f.OrgID, uuid.Nil, func(tx pgx.Tx) error { return svc.RevokeMemberAccess(bg, tx, f.OrgID, f.MemberID) })
	}

	require.NoError(t, revoke())
	assert.True(t, revoked(live1))
	assert.True(t, revoked(live2))
	for name, id := range map[string]uuid.UUID{"expired": expired, "other member": other, "other org": inB} {
		assert.False(t, revoked(id), name)
	}
	assert.Equal(t, access.StatusCanceled, status(t, pool, open.ID))
	assert.Equal(t, access.StatusApproved, status(t, pool, decided.ID))
	assert.Equal(t, access.StatusPending, status(t, pool, othersOpen.ID))
	for _, id := range []uuid.UUID{live1, live2} {
		assert.Equal(t, []map[string]any{{"user_id": f.MemberID.String(), "resource_id": f.ResourceID.String(), "reason": "deprovision"}},
			eventData(t, pool, "access.grant.revoke", id))
	}
	assert.Equal(t, []map[string]any{{"reason": "deprovision"}}, eventData(t, pool, "access.request.cancel", open.ID))
	var users, kinds int
	require.NoError(t, pool.QueryRow(bg, `SELECT count(actor_user_id), count(*) FILTER (WHERE actor_kind = 'system') FROM audit_event
		WHERE action IN ('access.grant.revoke', 'access.request.cancel')`).Scan(&users, &kinds))
	assert.Zero(t, users, "no actor user")
	assert.Equal(t, 3, kinds)

	events := len(dbtest.AuditActions(t, pool))
	require.NoError(t, revoke())
	assert.Len(t, dbtest.AuditActions(t, pool), events, "a second call writes nothing")
}
