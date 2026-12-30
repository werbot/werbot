package modules

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

const childLimitText = "plan limit reached: child_organizations: this limit ends after the first payment, which can take up to a day to arrive"

// childLimitRig is orgsRig with one more parent, without a child, whose plan allows three;
// the plans of a and b have no such limit.
type childLimitRig struct {
	*orgsRig
	parent dbtest.Tenant
	plans  *limits.Plans
	src    *planSource
}

func newChildLimitRig(t *testing.T) *childLimitRig {
	t.Helper()
	r := &childLimitRig{orgsRig: newOrgsRig(t)}
	r.parent = dbtest.NewTenant(t, r.pool, "parent")
	r.plans, r.src = planned(t, map[uuid.UUID]sdk.Plan{r.parent.ID: {Limits: map[sdk.Limit]int64{sdk.LimitChildOrganizations: 3}}})
	r.limits = limits.New(r.plans)
	r.serve(t)
	return r
}

func (r *childLimitRig) create(t *testing.T) (uuid.UUID, error) {
	t.Helper()
	return r.orgs.Create(asUser(t, r.parent, r.parent.Admin, principal.RoleAdmin), r.parent.ID, "New", uuid.NewString()+"@acme.test")
}

func (r *childLimitRig) children(t *testing.T) int {
	t.Helper()
	return r.count(t, "SELECT count(*) FROM organization WHERE parent_id = $1", r.parent.ID)
}

// full checks that one more child is refused and costs nothing: no organization, letter,
// event or place in a count of calls.
func (r *childLimitRig) full(t *testing.T, why string) {
	t.Helper()
	const counts = "SELECT coalesce(sum(count), 0) FROM rate_limit"
	organizations, counted, mails, since := r.count(t, organizationsSQL), r.count(t, counts), len(r.mails.Sent()), r.now(t)
	require.Positive(t, counted, "control: a child that was made is counted")
	_, err := r.create(t)
	refusal(t, err, connect.CodeFailedPrecondition, childLimitText, why)
	require.ErrorIs(t, err, sdk.ErrLimitReached, why)
	assert.Equal(t, organizations, r.count(t, organizationsSQL), why)
	assert.Equal(t, counted, r.count(t, counts), why)
	assert.Len(t, r.mails.Sent(), mails, why)
	assert.Empty(t, r.events(t, r.parent.ID, since), why)
	assert.Empty(t, r.events(t, uuid.Nil, since), why)
}

// TestCreateChildLimit: three children pass and the fourth does not, until the plan has no
// such limit. Another parent is not limited.
func TestCreateChildLimit(t *testing.T) {
	r := newChildLimitRig(t)
	for i := range 3 {
		_, err := r.create(t)
		require.NoError(t, err, i)
	}
	r.full(t, "the fourth")
	for range 3 {
		_, err := r.orgs.Create(r.admin(t), r.a.ID, "New", uuid.NewString()+"@acme.test")
		require.NoError(t, err, "a has four then")
	}
	r.src.set(r.plans, r.parent.ID, sdk.Plan{})
	_, err := r.create(t)
	require.NoError(t, err, "a plan without the limit")
	assert.Equal(t, 4, r.children(t))
	r.untouched(t)
}

// TestCreateChildLimitCountsDeleted: a child keeps its place until it is purged, so who
// deletes children cannot make more of them.
func TestCreateChildLimitCountsDeleted(t *testing.T) {
	r := newChildLimitRig(t)
	var ids []uuid.UUID
	for i := range 3 {
		id, err := r.create(t)
		require.NoError(t, err, i)
		ids = append(ids, id)
	}
	r.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", ids[0])
	r.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '30 days' WHERE id = $1", ids[1])
	r.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now(), purge_started_at = now() WHERE id = $1", ids[2])
	r.full(t, "suspended, deleted and purging")
	r.exec(t, "DELETE FROM organization WHERE id = $1", ids[2])
	_, err := r.create(t)
	require.NoError(t, err, "one is gone")
	r.untouched(t)
}

// TestCreateChildLimitAtOnce: of eight calls that have all seen a free place exactly three
// make a child.
func TestCreateChildLimitAtOnce(t *testing.T) {
	r := newChildLimitRig(t)
	login := dbtest.LoginPool(t, r.pool) // sees the wait events of the others
	ctx := context.WithoutCancel(t.Context())
	cfg := r.pool.Config()
	cfg.MaxConns = 8 // one for each call
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	defer pool.Close()
	r.pool = pool
	r.serve(t)
	tx, err := r.sys.Begin(ctx)
	require.NoError(t, err)
	defer tx.Rollback(ctx) //nolint:errcheck // a no-op after Commit
	_, err = tx.Exec(ctx, "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE", r.parent.ID)
	require.NoError(t, err)
	var made atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := r.create(t); err != nil {
				assert.ErrorContains(t, err, childLimitText)
				return
			}
			made.Add(1)
		})
	}
	var waiting int
	require.Eventually(t, func() bool {
		return login.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting) == nil && waiting == 8
	}, orgsWait-time.Second, 5*time.Millisecond, "all eight wait for the parent")
	require.NoError(t, tx.Commit(ctx))
	wg.Wait()
	assert.EqualValues(t, 3, made.Load())
	assert.Equal(t, 3, r.children(t))
	assert.Len(t, r.mails.Sent(), 3)
	r.untouched(t)
}

// TestCreateChildNoSource: without a source of plans, as on an installation of its own,
// only the count per hour limits children.
func TestCreateChildNoSource(t *testing.T) {
	r := newChildLimitRig(t)
	r.limits = limits.New(limits.NewPlans(slog.New(slog.DiscardHandler)))
	r.serve(t)
	for i := range 5 {
		_, err := r.create(t)
		require.NoError(t, err, i)
	}
	assert.Equal(t, 5, r.children(t))
	r.untouched(t)
}

// TestHostLimitsChildren: Limits.Check of a module counts the children, which a transaction
// of the parent does not see.
func TestHostLimitsChildren(t *testing.T) {
	r := newChildLimitRig(t)
	h := keepHost(t, Config{Pool: r.pool, Plans: r.plans, Limits: r.limits}, sdk.Module{Name: "t"})
	for i := range 3 {
		require.NoError(t, h.Limits().Check(t.Context(), r.parent.ID, sdk.LimitChildOrganizations), i)
		dbtest.NewChildTenant(t, r.pool, r.parent.ID, "x")
	}
	require.ErrorIs(t, h.Limits().Check(t.Context(), r.parent.ID, sdk.LimitChildOrganizations), sdk.ErrLimitReached)
	require.NoError(t, h.Limits().Check(t.Context(), r.a.ID, sdk.LimitChildOrganizations), "a has no such limit")
}

// TestCreateChildLoadsPlanFirst: the plan is asked for while the creation holds no
// connection. The source may need one of the same pool, and an unknown plan has no limit.
func TestCreateChildLoadsPlanFirst(t *testing.T) {
	r := newChildLimitRig(t)
	src := &poolSource{pool: r.pool}
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(src))
	r.limits = limits.New(plans)
	r.serve(t)
	_, err := r.create(t)
	require.NoError(t, err)
	assert.Equal(t, []int32{0}, src.inUse)
}
