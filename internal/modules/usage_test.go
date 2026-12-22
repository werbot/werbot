package modules

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/usage"
	"github.com/werbot/werbot/sdk"
)

// TestHostUsageAndLimits: Usage counts and Limits checks the organization
// asked for, never another one.
func TestHostUsageAndLimits(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	a, b := dbtest.NewTenant(t, pool, "a"), dbtest.NewTenant(t, pool, "b")
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{
		a.ID: {Limits: map[sdk.Limit]int64{sdk.LimitGatewayPools: 2}},
		b.ID: {Limits: map[sdk.Limit]int64{sdk.LimitGatewayPools: 2}},
	})
	h := keepHost(t, Config{Pool: pool, Plans: plans, Limits: limits.New(plans)}, sdk.Module{Name: "t"})
	now := time.Now()
	_, err := sys.Exec(t.Context(), `DELETE FROM usage_daily`)
	require.NoError(t, err)
	for _, s := range []struct {
		org  uuid.UUID
		kind string
	}{{a.ID, "human"}, {a.ID, "human"}, {a.ID, "agent"}, {b.ID, "human"}} {
		_, err := sys.Exec(t.Context(), `INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, $2, $3, $4)`, s.org, now.UTC(), s.kind, uuid.New())
		require.NoError(t, err)
	}

	for org, want := range map[uuid.UUID]sdk.UsageCounts{a.ID: {Humans: 2, Agents: 1}, b.ID: {Humans: 1}} {
		got, err := h.Usage().Active(t.Context(), org, now.AddDate(0, 0, -29), now)
		require.NoError(t, err)
		assert.Equal(t, want, got)
		var core usage.Counts
		require.NoError(t, dbx.InOrg(t.Context(), pool, org, uuid.Nil, func(tx pgx.Tx) (err error) {
			core, err = usage.Active(t.Context(), tx, org, now.AddDate(0, 0, -29), now)
			return err
		}))
		assert.Equal(t, sdk.UsageCounts(core), got)
	}

	check := func(org uuid.UUID) error { return h.Limits().Check(t.Context(), org, sdk.LimitGatewayPools) }
	require.NoError(t, check(a.ID), "positive control: 1 of 2 pools")
	dbtest.Gateway(t, pool, a.ID, "second")
	err = check(a.ID)
	require.ErrorIs(t, err, sdk.ErrLimitReached)
	require.EqualError(t, err, "plan limit reached: gateway_pools")
	require.NoError(t, check(b.ID), "B has room")

	src.set(plans, a.ID, sdk.Plan{})
	require.NoError(t, check(a.ID), "no limit in the plan")

	_, err = h.Usage().Active(t.Context(), uuid.Nil, now, now)
	require.Error(t, err)
	asked := src.calls
	require.ErrorIs(t, check(uuid.Nil), dbx.ErrNoOrg)
	assert.Equal(t, asked, src.calls, "no plan is asked for without an organization")

	free := keepHost(t, Config{Pool: pool, Logger: slog.New(slog.DiscardHandler)}, sdk.Module{Name: "t"})
	require.NoError(t, free.Limits().Check(t.Context(), a.ID, sdk.LimitGatewayPools), "a host without limits")
}

// poolSource notes how many connections of pool are in use when it is asked.
type poolSource struct {
	pool  *pgxpool.Pool
	inUse []int32
}

func (s *poolSource) Plan(context.Context, uuid.UUID) (sdk.Plan, error) {
	s.inUse = append(s.inUse, s.pool.Stat().AcquiredConns())
	return sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitGatewayPools: 0}}, nil
}

// TestLimitsCheckLoadsPlanFirst: the plan is asked for while the check holds
// no connection: the source may need one of the same pool.
func TestLimitsCheckLoadsPlanFirst(t *testing.T) {
	pool, _ := dbtest.New(t)
	src := &poolSource{pool: pool}
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(src))
	h := keepHost(t, Config{Pool: pool, Plans: plans, Limits: limits.New(plans)}, sdk.Module{Name: "t"})
	for range 2 {
		require.ErrorIs(t, h.Limits().Check(t.Context(), dbtest.Org(t, pool), sdk.LimitGatewayPools), sdk.ErrLimitReached)
	}
	assert.Equal(t, []int32{0, 0}, src.inUse)
}
