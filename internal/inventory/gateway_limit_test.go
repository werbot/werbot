package inventory_test

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// poolPlans allows each organization a number of gateway pools and counts the
// questions; an organization without an entry has no limit.
type poolPlans struct {
	allowed map[uuid.UUID]int64
	asked   atomic.Int32
	db      *pgxpool.Pool // set: every answer needs a connection of it
}

func (p *poolPlans) Plan(ctx context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	p.asked.Add(1)
	if p.db != nil {
		if err := p.db.Ping(ctx); err != nil {
			return sdk.Plan{}, err
		}
	}
	n, ok := p.allowed[orgID]
	if !ok {
		return sdk.Plan{}, nil
	}
	return sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitGatewayPools: n}}, nil
}

// limitPools gives e.gw the limits of allowed.
func (e gwEnv) limitPools(t *testing.T, allowed map[uuid.UUID]int64) *poolPlans {
	t.Helper()
	src, plans := &poolPlans{allowed: allowed}, limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(src))
	e.gw.PlanLimits = limits.New(plans)
	return src
}

func (e gwEnv) pools(t *testing.T, orgID uuid.UUID) int {
	t.Helper()
	return e.count(t, "SELECT count(*) FROM gateway WHERE org_id = $1", orgID)
}

func assertPoolLimit(t *testing.T, err error) {
	t.Helper()
	require.ErrorIs(t, err, sdk.ErrLimitReached)
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.EqualError(t, err, "plan limit reached: gateway_pools")
}

// TestCreateGatewayLimit: a pool over the limit is refused and leaves no row
// and no event; another organization and the pools there are go on.
func TestCreateGatewayLimit(t *testing.T) {
	e := gwSetup(t)
	ctxB, orgB := e.otherOrg(t)
	src := e.limitPools(t, map[uuid.UUID]int64{e.org: 1})
	member := dbtest.User(t, e.pool, e.org, "member")
	_, err := e.gw.Create(principal.With(t.Context(), principal.Principal{UserID: member, OrgID: e.org, Role: "member"}), "x")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.Zero(t, src.asked.Load(), "a refused caller asks for no plan")

	first := e.newPool(t, "first") // positive control
	_, err = e.gw.Create(e.ctx, "second")
	assertPoolLimit(t, err)
	assert.Equal(t, 1, e.pools(t, e.org))
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'gateway.create' AND org_id = $1", e.org))
	for _, name := range []string{"first", "second"} {
		_, err = e.gw.Create(ctxB, name)
		require.NoError(t, err, "the limit of A is not the one of B")
	}
	assert.Equal(t, 2, e.pools(t, orgB))

	e.limitPools(t, map[uuid.UUID]int64{e.org: 0})
	_, _, _, err = e.gw.CreateJoinToken(e.ctx, first.ID, 0, 0)
	require.NoError(t, err, "a new instance of a pool over the limit")
}

// TestLocalPoolLimit: the pool of the built-in gateway is created whatever
// the limit says, and takes a place.
func TestLocalPoolLimit(t *testing.T) {
	e := gwSetup(t)
	ctxB, orgB := e.otherOrg(t)
	e.limitPools(t, map[uuid.UUID]int64{e.org: 1, orgB: 1})
	_, err := e.gw.Create(ctxB, "own")
	require.NoError(t, err, "positive control: without the pool local")
	for range 2 {
		_, err = e.gw.CreateSystemJoinToken(t.Context(), e.org)
		require.NoError(t, err)
		_, err = e.gw.CreateSystemJoinToken(t.Context(), orgB)
		require.NoError(t, err, "over the limit")
	}
	_, err = e.gw.Create(e.ctx, "own")
	assertPoolLimit(t, err)
	assert.Equal(t, 1, e.pools(t, e.org))
	assert.Equal(t, 2, e.pools(t, orgB))
}

// TestCreateGatewayLimitConcurrent: while a creation that took the limit lock
// is open, another one waits for it before it inserts or locks the pools of
// the organization, so one of the same name does not deadlock, and is
// refused when the first took the last place.
func TestCreateGatewayLimitConcurrent(t *testing.T) {
	e := gwSetup(t)
	e.limitPools(t, map[uuid.UUID]int64{e.org: 1})
	org := e.gw.PlanLimits.For(t.Context(), e.org)
	first, err := e.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = first.Rollback(context.WithoutCancel(t.Context())) })
	_, err = first.Exec(t.Context(), "SELECT set_config('werbot.org_id', $1, true)", e.org.String())
	require.NoError(t, err)
	require.NoError(t, org.Check(t.Context(), first, sdk.LimitGatewayPools))

	second := make(chan error, 1)
	go func() {
		_, err := e.gw.Create(e.ctx, "edge")
		second <- err
	}()
	require.Eventually(t, func() bool {
		return e.count(t, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`) == 1
	}, 10*time.Second, 5*time.Millisecond)
	_, err = first.Exec(t.Context(), "INSERT INTO gateway (org_id, name, host_key_ciphertext, host_key_key_id) VALUES ($1, 'edge', '\\x00', 'test')", e.org)
	require.NoError(t, err, "the waiting creation holds no row")
	_, err = first.Exec(t.Context(), "SELECT pg_advisory_xact_lock(1464160834, hashtext($1))", e.org.String()) // LockOrgPools
	require.NoError(t, err, "nor the lock of the pools")
	require.NoError(t, first.Commit(t.Context()))
	assertPoolLimit(t, <-second)
	assert.Equal(t, 1, e.pools(t, e.org))
}

// TestCreateGatewayLimitPlanBeforeTransaction: the source of plans reads the
// pool of the service, which has one connection. A creation that asked for
// the plan inside its transaction would wait for itself and go on without a
// limit.
func TestCreateGatewayLimitPlanBeforeTransaction(t *testing.T) {
	e := gwSetup(t)
	cfg := e.pool.Config()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(one.Close)
	e.gw = inventory.NewGateways(one, e.ca, e.keys, "https://web.example")
	src := e.limitPools(t, map[uuid.UUID]int64{e.org: 0})
	src.db = one
	_, err = e.gw.Create(e.ctx, "edge")
	assertPoolLimit(t, err)
	assert.Equal(t, int32(1), src.asked.Load())
	assert.Zero(t, e.pools(t, e.org))
}
