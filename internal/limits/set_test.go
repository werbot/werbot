package limits

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/pgnotify"
	"github.com/werbot/werbot/sdk"
)

// set is Set in a transaction of its own.
func (e *env) set(t *testing.T, orgID uuid.UUID, l sdk.Limit, value int64, setBy string) error {
	t.Helper()
	return dbx.System(t.Context(), e.pool, dbx.ReasonModule, func(tx pgx.Tx) error {
		return Set(t.Context(), tx, orgID, l, value, setBy)
	})
}

func (e *env) list(t *testing.T, orgIDs ...uuid.UUID) (out map[uuid.UUID]map[sdk.Limit]int64) {
	t.Helper()
	require.NoError(t, dbx.System(t.Context(), e.pool, dbx.ReasonModule, func(tx pgx.Tx) (err error) {
		out, err = List(t.Context(), tx, orgIDs)
		return err
	}))
	return out
}

// TestSet: a quota is one row that names who set it last, and each change tells every
// server; a value below 0 removes the row. Neither the parent nor B with a child of its
// own changes.
func TestSet(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitActiveHumans
	child, foreign := dbtest.NewChildTenant(t, e.pool, e.a.ID, "child"), dbtest.NewChildTenant(t, e.pool, e.b.ID, "foreign")
	require.NoError(t, e.set(t, foreign.ID, l, 7, "msp:b"))
	require.NoError(t, e.set(t, child.ID, sdk.LimitGatewayPools, 9, "msp:a"))
	others := []uuid.UUID{e.a.ID, e.b.ID, foreign.ID}
	var before []map[string]int
	for _, org := range others {
		before = append(before, dbtest.Rows(t, e.pool, org))
	}

	conn, err := e.pool.Acquire(t.Context())
	require.NoError(t, err)
	defer conn.Release()
	_, err = conn.Exec(t.Context(), "LISTEN "+pgnotify.OrgPlanChanged)
	require.NoError(t, err)
	notified := func() {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		n, err := conn.Conn().WaitForNotification(ctx)
		require.NoError(t, err)
		assert.Equal(t, child.ID.String(), n.Payload)
	}
	type row struct {
		Value int64
		SetBy string
	}
	rows := func() []row {
		t.Helper()
		found, err := e.sys.Query(t.Context(), `SELECT value, set_by FROM org_limit WHERE org_id = $1 AND "limit" = $2`, child.ID, string(l))
		require.NoError(t, err)
		out, err := pgx.CollectRows(found, pgx.RowToStructByPos[row])
		require.NoError(t, err)
		return out
	}

	require.NoError(t, e.set(t, child.ID, l, 3, "msp:one"))
	assert.Equal(t, []row{{3, "msp:one"}}, rows())
	notified()
	e.exec(t, "UPDATE org_limit SET updated_at = now() - interval '1 day' WHERE org_id = $1", child.ID)
	require.NoError(t, e.set(t, child.ID, l, 0, "msp:two"))
	assert.Equal(t, []row{{0, "msp:two"}}, rows())
	notified()
	var fresh bool
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT updated_at > now() - interval '1 hour' FROM org_limit WHERE org_id = $1 AND "limit" = $2`,
		child.ID, string(l)).Scan(&fresh))
	assert.True(t, fresh, "updated_at")
	require.NoError(t, e.set(t, child.ID, l, -1, "msp:one"))
	assert.Empty(t, rows())
	notified()
	err = e.set(t, child.ID, l, -1, "msp:one")
	require.ErrorIs(t, err, apperr.ErrNotFound)
	assert.ErrorContains(t, err, "quota not set")
	require.Error(t, e.set(t, child.ID, l, 1, strings.Repeat("x", 129)))
	assert.Empty(t, rows())

	assert.Equal(t, map[uuid.UUID]map[sdk.Limit]int64{child.ID: {sdk.LimitGatewayPools: 9}, foreign.ID: {l: 7}},
		e.list(t, e.a.ID, child.ID, e.b.ID, foreign.ID))
	for i, org := range others {
		assert.Equal(t, before[i], dbtest.Rows(t, e.pool, org))
	}
}

// TestSetLowersOnly: the smaller one of the plan and the quota counts from the next check
// on, also without a source of plans.
func TestSetLowersOnly(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitActiveHumans
	child := dbtest.NewChildTenant(t, e.pool, e.a.ID, "child") // its 3 members joined long before noon
	e.limit(child.ID, l, 2)
	joined := func(n int) {
		t.Helper()
		for range n {
			e.member(t, child.ID, noon)
		}
	}
	joined(1)
	require.NoError(t, e.check(t, child.ID, l, uuid.Nil), "control: 1 of 2 places")
	require.NoError(t, e.set(t, child.ID, l, 1, "msp:a"))
	assertReached(t, e.check(t, child.ID, l, uuid.Nil), l)
	require.NoError(t, e.check(t, e.a.ID, l, uuid.Nil), "the parent")
	require.NoError(t, e.set(t, child.ID, l, 100, "msp:a"))
	require.NoError(t, e.check(t, child.ID, l, uuid.Nil))
	joined(1)
	assertReached(t, e.check(t, child.ID, l, uuid.Nil), l) // the plan stays

	plans, _ := newPlans(t, nil)
	e.svc = New(plans)
	require.NoError(t, e.check(t, child.ID, l, uuid.Nil), "control: no source of plans, 2 of 100 places")
	require.NoError(t, e.set(t, child.ID, l, 2, "msp:a"))
	assertReached(t, e.check(t, child.ID, l, uuid.Nil), l)
	require.NoError(t, e.set(t, child.ID, l, -1, "msp:a"))
	require.NoError(t, e.check(t, child.ID, l, uuid.Nil), "no limit left")
}

// TestList: every limit of each organization asked for, and of no other one.
func TestList(t *testing.T) {
	e := newEnv(t)
	first, second := dbtest.NewChildTenant(t, e.pool, e.a.ID, "first"), dbtest.NewChildTenant(t, e.pool, e.a.ID, "second")
	none, foreign := dbtest.NewChildTenant(t, e.pool, e.a.ID, "none"), dbtest.NewChildTenant(t, e.pool, e.b.ID, "foreign")
	for _, q := range []struct {
		org   uuid.UUID
		l     sdk.Limit
		value int64
	}{{first.ID, sdk.LimitActiveHumans, 3}, {first.ID, sdk.LimitActiveAgents, 0}, {second.ID, sdk.LimitGatewayPools, 1}, {foreign.ID, sdk.LimitActiveHumans, 9}} {
		require.NoError(t, e.set(t, q.org, q.l, q.value, "msp:test"))
	}
	assert.Equal(t, map[uuid.UUID]map[sdk.Limit]int64{
		first.ID:  {sdk.LimitActiveHumans: 3, sdk.LimitActiveAgents: 0},
		second.ID: {sdk.LimitGatewayPools: 1},
	}, e.list(t, first.ID, second.ID, none.ID))
	assert.Empty(t, e.list(t))
}
