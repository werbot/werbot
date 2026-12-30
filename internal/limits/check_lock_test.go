package limits

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

const insertPool = "INSERT INTO gateway (org_id, name, host_key_ciphertext, host_key_key_id) VALUES ($1, $2, '\\x00', 'test')"

// createPool checks gateway_pools and adds a pool to orgID, whose limits are
// org.
func createPool(t *testing.T, tx pgx.Tx, org Org, orgID uuid.UUID) error {
	if err := org.Check(t.Context(), tx, sdk.LimitGatewayPools); err != nil {
		return err
	}
	_, err := tx.Exec(t.Context(), insertPool, orgID, uuid.NewString())
	return err
}

// begin opens a transaction in orgID that ends with the test at the latest.
func (e *env) begin(t *testing.T, orgID uuid.UUID) pgx.Tx {
	t.Helper()
	tx, err := e.pool.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(t.Context()) })
	_, err = tx.Exec(t.Context(), "SELECT set_config('werbot.org_id', $1, true)", orgID.String())
	require.NoError(t, err)
	return tx
}

func (e *env) pools(t *testing.T, orgID uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM gateway WHERE org_id = $1", orgID).Scan(&n))
	return n
}

// waitForLock returns when a transaction waits for an advisory lock.
func (e *env) waitForLock(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool {
		var waits bool
		err := e.sys.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database()))`).Scan(&waits)
		return err == nil && waits
	}, 10*time.Second, 5*time.Millisecond)
}

// TestCheckConcurrent: of two creations at the last place the second waits
// for the first: it is refused when that one commits and passes when it
// rolls back.
func TestCheckConcurrent(t *testing.T) {
	for desc, commit := range map[string]bool{"first commits": true, "first rolls back": false} {
		t.Run(desc, func(t *testing.T) {
			e := newEnv(t) // one pool
			e.limit(e.a.ID, sdk.LimitGatewayPools, 2)
			org := e.svc.For(t.Context(), e.a.ID)
			first := e.begin(t, e.a.ID)
			require.NoError(t, createPool(t, first, org, e.a.ID))
			second := make(chan error, 1)
			go func() {
				second <- e.inOrg(t, e.a.ID, func(tx pgx.Tx) error { return createPool(t, tx, org, e.a.ID) })
			}()
			e.waitForLock(t)
			if commit {
				require.NoError(t, first.Commit(t.Context()))
				assertReached(t, <-second, sdk.LimitGatewayPools)
			} else {
				require.NoError(t, first.Rollback(t.Context()))
				require.NoError(t, <-second)
			}
			assert.Equal(t, 2, e.pools(t, e.a.ID))
		})
	}
}

// TestCheckSourceOnSamePool: creations take every connection of a small pool
// while no plan is known and the source reads the same pool. The plan still
// arrives, because For needs no transaction, and the last place goes to one.
func TestCheckSourceOnSamePool(t *testing.T) {
	e := newEnv(t) // one pool
	cfg := e.pool.Config()
	cfg.MaxConns = 4
	small, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(small.Close)
	plans, logs := newPlans(t, sourceFunc(func(ctx context.Context, _ uuid.UUID) (sdk.Plan, error) {
		time.Sleep(50 * time.Millisecond) // so that transactions opened before For would hold every connection
		var allowed int64
		err := small.QueryRow(ctx, "SELECT 2").Scan(&allowed)
		return sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitGatewayPools: allowed}}, err
	}))
	svc := New(plans)
	var (
		wg     sync.WaitGroup
		passed atomic.Int32
	)
	start := time.Now()
	for range 3 * cfg.MaxConns {
		wg.Go(func() {
			org := svc.For(t.Context(), e.a.ID)
			err := dbx.InOrg(t.Context(), small, e.a.ID, uuid.Nil, func(tx pgx.Tx) error { return createPool(t, tx, org, e.a.ID) })
			if err == nil {
				passed.Add(1)
				return
			}
			assert.ErrorIs(t, err, sdk.ErrLimitReached)
		})
	}
	wg.Wait()
	assert.Less(t, time.Since(start), sourceTimeout)
	assert.Equal(t, int32(1), passed.Load())
	assert.Equal(t, 2, e.pools(t, e.a.ID))
	assert.Zero(t, logs.count("org plan unavailable"))
}

// TestCheckConcurrentTwoLimits: many creations under two limits and in two
// organizations at once all end, and each organization is filled exactly.
func TestCheckConcurrentTwoLimits(t *testing.T) {
	e := newEnv(t) // one pool and three people who just joined each
	plan := sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitGatewayPools: 4, sdk.LimitActiveHumans: 6}}
	e.src.set(e.a.ID, plan)
	e.src.set(e.b.ID, plan)
	users := map[uuid.UUID][]uuid.UUID{}
	stranger := dbtest.Org(t, e.pool)
	const n = 8
	for _, orgID := range []uuid.UUID{e.a.ID, e.b.ID} {
		for range n {
			users[orgID] = append(users[orgID], dbtest.User(t, e.pool, stranger, "member"))
		}
	}
	var (
		wg     sync.WaitGroup
		mu     sync.Mutex
		passed = map[uuid.UUID]map[sdk.Limit]int{e.a.ID: {}, e.b.ID: {}}
	)
	run := func(orgID uuid.UUID, l sdk.Limit, create func(pgx.Tx, Org) error) {
		wg.Go(func() {
			org := e.svc.For(t.Context(), orgID)
			err := e.inOrg(t, orgID, func(tx pgx.Tx) error { return create(tx, org) })
			if err == nil {
				mu.Lock()
				defer mu.Unlock()
				passed[orgID][l]++
				return
			}
			assert.ErrorIs(t, err, sdk.ErrLimitReached)
		})
	}
	for orgID, joining := range users {
		for _, user := range joining {
			run(orgID, sdk.LimitGatewayPools, func(tx pgx.Tx, org Org) error { return createPool(t, tx, org, orgID) })
			run(orgID, sdk.LimitActiveHumans, func(tx pgx.Tx, org Org) error {
				if err := org.CheckSubject(t.Context(), tx, sdk.LimitActiveHumans, user); err != nil {
					return err
				}
				_, err := tx.Exec(t.Context(), "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", orgID, user)
				return err
			})
		}
	}
	wg.Wait()
	want := map[sdk.Limit]int{sdk.LimitGatewayPools: 3, sdk.LimitActiveHumans: 3}
	assert.Equal(t, map[uuid.UUID]map[sdk.Limit]int{e.a.ID: want, e.b.ID: want}, passed)
	assert.Equal(t, 4, e.pools(t, e.a.ID))
	assert.Equal(t, 4, e.pools(t, e.b.ID))
}

// TestCheckLocksPerOrg: an open creation in A holds back neither B nor
// another limit of A.
func TestCheckLocksPerOrg(t *testing.T) {
	e := newEnv(t)
	plan := sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitGatewayPools: 5, sdk.LimitActiveHumans: 5}}
	e.src.set(e.a.ID, plan)
	e.src.set(e.b.ID, plan)
	require.NoError(t, createPool(t, e.begin(t, e.a.ID), e.svc.For(t.Context(), e.a.ID), e.a.ID))
	check := func(orgID uuid.UUID, l sdk.Limit) error {
		org := e.svc.For(t.Context(), orgID)
		return e.inOrg(t, orgID, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "SET LOCAL lock_timeout = '500ms'")
			require.NoError(t, err)
			return org.Check(t.Context(), tx, l)
		})
	}
	require.NoError(t, check(e.b.ID, sdk.LimitGatewayPools))
	require.NoError(t, check(e.a.ID, sdk.LimitActiveHumans))
	err := check(e.a.ID, sdk.LimitGatewayPools)
	require.ErrorContains(t, err, "55P03", "the lock is held")
	assert.NotErrorIs(t, err, sdk.ErrLimitReached)
}
