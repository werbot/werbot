package policy

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestNameSupport: a command rule names a person of support, and a command is tried
// as this person, while the access runs; once it has expired neither is possible,
// also before the membership is removed.
func TestNameSupport(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	support, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.org, Name: "a"})
	dbtest.GrantSupport(t, e.pool, request)
	dbtest.Unchanged(t, e.pool, dbtest.NewFullTenant(t, e.pool, "b").ID)
	rule := func(name string) error {
		_, err := e.svc.CreateCommandRule(e.ctx, e.org, CommandRuleInput{Name: name, Subjects: Subjects{Users: []uuid.UUID{support}},
			Selector: Selector{ResourceIDs: []uuid.UUID{r}}, Classes: []string{"destructive"}, Effect: "deny"})
		return err
	}
	require.NoError(t, rule("running"))
	require.NoError(t, e.svc.requireMember(e.ctx, e.org, support))

	_, err := e.sys.Exec(e.ctx, "UPDATE membership SET created_at = now() - interval '1 hour', expires_at = now() - interval '1 second' WHERE user_id = $1", support)
	require.NoError(t, err)
	assert.ErrorIs(t, rule("expired"), apperr.ErrInvalidArgument)
	assert.ErrorIs(t, e.svc.requireMember(e.ctx, e.org, support), apperr.ErrNotFound)
	assert.NoError(t, e.svc.requireMember(e.ctx, e.org, e.owner), "a member")
}

// TestSnapshotSupportUsers: the snapshot lists the people of support of its organization, also
// when the access has expired and until the membership is gone, and CheckAccess does not
// let them in by a permit for everybody.
func TestSnapshotSupportUsers(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	b := dbtest.NewFullTenant(t, e.pool, "b")
	_, ofB := dbtest.NewSupport(t, e.pool, b)
	dbtest.GrantSupport(t, e.pool, ofB)
	support, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.org, Name: "a"})
	dbtest.GrantSupport(t, e.pool, request)
	dbtest.Unchanged(t, e.pool, b.ID)
	_, err := e.svc.CreateCustomPolicy(e.ctx, e.org, CustomPolicyInput{Name: "all", Cedar: "permit (principal, action, resource);", Enabled: true})
	require.NoError(t, err)
	listed := func() []uuid.UUID {
		snap, err := e.svc.Snapshot(e.ctx, e.org)
		require.NoError(t, err)
		return snap.SupportUsers
	}
	allowed := func(user uuid.UUID) bool {
		d, err := e.svc.CheckAccess(e.ctx, e.org, user, r, ip10, time.Time{}, 0)
		require.NoError(t, err)
		return d.Allow
	}
	assert.Equal(t, []uuid.UUID{support}, listed())
	assert.False(t, allowed(support))
	assert.True(t, allowed(e.owner), "a member")
	_, err = e.sys.Exec(e.ctx, `WITH r AS (UPDATE support_access_request SET role = 'member' WHERE id = $1)
		UPDATE membership SET role = 'member' WHERE support_request_id = $1`, request)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{support}, listed(), "in the role member")
	assert.False(t, allowed(support))

	_, err = e.sys.Exec(e.ctx, "UPDATE membership SET created_at = now() - interval '1 hour', expires_at = now() - interval '1 second' WHERE user_id = $1", support)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{support}, listed(), "expired")
	assert.False(t, allowed(support))
	dbtest.EndSupport(t, e.pool, request)
	assert.Empty(t, listed())
}

// TestSupportDrafts: a draft of a permit for everybody does not let support in, also when it is
// the first custom policy of the organization.
func TestSupportDrafts(t *testing.T) {
	e := setup(t)
	r := e.resource(t, e.org)
	support, request := dbtest.NewSupport(t, e.pool, dbtest.Tenant{ID: e.org, Name: "a"})
	dbtest.GrantSupport(t, e.pool, request)
	dbtest.Unchanged(t, e.pool, dbtest.NewFullTenant(t, e.pool, "b").ID)
	drafts := []Draft{customDraft(t, uuid.New(), "permit (principal, action, resource);", true)}
	reqs := []EvalRequest{{UserID: e.owner, ResourceID: r, Op: OpConnect, IP: ip10}, {UserID: support, ResourceID: r, Op: OpConnect, IP: ip10}}
	d := evaluate(t, e, drafts, reqs...)
	assert.True(t, d[0].Allow, "a member")
	assert.False(t, d[1].Allow)
}

// TestSupportListUnreadable: a list of support that cannot be read is an error, not an
// organization without support.
func TestSupportListUnreadable(t *testing.T) {
	e := setup(t)
	tx, err := e.pool.Begin(e.ctx)
	require.NoError(t, err)
	require.NoError(t, tx.Rollback(e.ctx))
	require.Error(t, loadSupport(e.ctx, newStore(tx), &Snapshot{OrgID: e.org}))
}
