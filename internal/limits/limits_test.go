package limits

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

// env is a database with two organizations and a Service whose plans the
// test sets.
type env struct {
	pool, sys *pgxpool.Pool
	a, b      dbtest.Tenant
	src       *source
	logs      *logBuffer
	svc       *Service
}

func newEnv(t *testing.T) *env {
	t.Helper()
	pool, _ := dbtest.New(t)
	e := &env{pool: pool, sys: dbtest.SystemPool(t, pool), a: dbtest.NewTenant(t, pool, "a"), b: dbtest.NewTenant(t, pool, "b"), src: newSource()}
	plans, logs := newPlans(t, e.src)
	e.logs, e.svc = logs, New(plans)
	return e
}

// limit gives orgID a plan with the limit l.
func (e *env) limit(orgID uuid.UUID, l sdk.Limit, value int64) {
	e.src.set(orgID, sdk.Plan{Limits: map[sdk.Limit]int64{l: value}})
	e.svc.plans.Invalidate(orgID)
}

// noLimit gives orgID a plan without limits.
func (e *env) noLimit(orgID uuid.UUID) {
	e.src.set(orgID, sdk.Plan{})
	e.svc.plans.Invalidate(orgID)
}

// own sets org_limit of orgID, nil: no row.
func (e *env) own(t *testing.T, orgID uuid.UUID, l sdk.Limit, value *int64) {
	t.Helper()
	e.exec(t, `DELETE FROM org_limit WHERE org_id = $1 AND "limit" = $2`, orgID, string(l))
	if value != nil {
		e.exec(t, `INSERT INTO org_limit (org_id, "limit", value, set_by) VALUES ($1, $2, $3, 'test')`, orgID, string(l), *value)
	}
}

func (e *env) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// inOrg runs fn in a transaction of orgID and returns its error.
func (e *env) inOrg(t *testing.T, orgID uuid.UUID, fn func(pgx.Tx) error) error {
	t.Helper()
	return dbx.InOrg(t.Context(), e.pool, orgID, uuid.Nil, fn)
}

func TestValue(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitGatewayPools
	value := func(orgID uuid.UUID) (v int64, limited bool) {
		org := e.svc.For(t.Context(), orgID)
		require.NoError(t, e.inOrg(t, orgID, func(tx pgx.Tx) (err error) {
			v, limited, err = org.Value(t.Context(), tx, l)
			return err
		}))
		return v, limited
	}
	for _, tt := range []struct {
		desc        string
		plan, own   *int64
		want        int64
		wantLimited bool
	}{
		{"neither", nil, nil, 0, false},
		{"plan", new(int64(5)), nil, 5, true},
		{"organization", nil, new(int64(3)), 3, true},
		{"organization smaller", new(int64(5)), new(int64(3)), 3, true},
		{"plan smaller", new(int64(5)), new(int64(10)), 5, true},
		{"plan 0", new(int64(0)), new(int64(10)), 0, true},
		{"plan negative", new(int64(-1)), nil, 0, true},
	} {
		t.Run(tt.desc, func(t *testing.T) {
			e.noLimit(e.a.ID)
			if tt.plan != nil {
				e.limit(e.a.ID, l, *tt.plan)
			}
			e.own(t, e.a.ID, l, tt.own)
			got, limited := value(e.a.ID)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantLimited, limited)
			_, limited = value(e.b.ID)
			assert.False(t, limited, "B has no limit")
		})
	}
	t.Run("another limit", func(t *testing.T) {
		e.limit(e.a.ID, sdk.LimitActiveHumans, 1)
		e.own(t, e.a.ID, l, nil)
		e.own(t, e.a.ID, sdk.LimitActiveAgents, new(int64(1)))
		_, limited := value(e.a.ID)
		assert.False(t, limited)
	})
	t.Run("plan unknown", func(t *testing.T) {
		e.own(t, e.a.ID, l, new(int64(1)))
		plans, _ := newPlans(t, e.src)
		e.src.fail(errSource)
		e.svc = New(plans)
		_, limited := value(e.a.ID)
		assert.False(t, limited)
	})
}

// TestForCanceled: a caller that gave up gets an error, not an organization
// without limits.
func TestForCanceled(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitGatewayPools
	e.limit(e.a.ID, l, 5)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for desc, orgID := range map[string]uuid.UUID{"known plan": e.a.ID, "unknown plan": e.b.ID} {
		require.ErrorIs(t, e.svc.For(ctx, orgID).Check(t.Context(), nil, l), context.Canceled, desc)
	}
}

func TestLimitErrorToConnect(t *testing.T) {
	err := error(&LimitError{sdk.LimitActiveAgents})
	require.ErrorIs(t, err, sdk.ErrLimitReached)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	var ce *connect.Error
	require.ErrorAs(t, apperr.ToConnect(err), &ce)
	assert.Equal(t, connect.CodeFailedPrecondition, ce.Code())
	assert.Equal(t, "plan limit reached: active_agents", ce.Message())
}

// TestOrgFree: a plan with the state free is free, and in a cloud one that is not known.
func TestOrgFree(t *testing.T) {
	e := newEnv(t)
	for state, want := range map[sdk.PlanState]bool{sdk.PlanFree: true, sdk.PlanActive: false, sdk.PlanPastDue: false, sdk.PlanFrozen: false, "": false} {
		e.src.set(e.a.ID, sdk.Plan{State: state})
		e.src.set(e.b.ID, sdk.Plan{State: sdk.PlanActive})
		e.svc.plans.InvalidateAll()
		assert.Equal(t, want, e.svc.For(t.Context(), e.a.ID).Free(), "state %q", state)
		assert.False(t, e.svc.For(t.Context(), e.b.ID).Free(), "the other organization")
	}
	assert.False(t, (*Service)(nil).For(t.Context(), e.a.ID).Free(), "no source")
	broken := newSource()
	broken.fail(assert.AnError)
	unknown, _ := newPlans(t, broken)
	svc := New(unknown)
	assert.False(t, svc.For(t.Context(), e.a.ID).Free(), "unknown plan, no cloud")
	svc.SetCloud(func() bool { return true })
	assert.True(t, svc.For(t.Context(), e.a.ID).Free(), "unknown plan in a cloud")
}

// TestCloud: a cloud has a source of plans and the license for it; a source that fails
// changes nothing.
func TestCloud(t *testing.T) {
	yes, no := func() bool { return true }, func() bool { return false }
	broken := newSource()
	broken.fail(assert.AnError)
	planned, _ := newPlans(t, broken)
	for name, c := range map[string]struct {
		plans    *Plans
		licensed func() bool
		want     bool
	}{
		"cloud": {planned, yes, true}, "own installation with the module": {planned, no, false}, "no license": {planned, nil, false},
		"no source": {NewPlans(nil), yes, false},
	} {
		s := New(c.plans)
		s.SetCloud(c.licensed)
		assert.Equal(t, c.want, s.Cloud(), name)
	}
	assert.False(t, (*Service)(nil).Cloud())
}
