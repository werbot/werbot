package inventory_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// steps is a SessionEnder whose nth step does do(n).
type steps struct {
	mu    sync.Mutex
	n     int
	ended int         // calls of EndRemoved
	keep  []uuid.UUID // sessions that are never finished
	do    func(n int, instances []uuid.UUID) (left int, wait bool, err error)
}

func (s *steps) EndOnInstances(_ context.Context, _ pgx.Tx, _ uuid.UUID, instances, _ []uuid.UUID) ([]uuid.UUID, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.n++
	left, wait, err := s.do(s.n, instances)
	return append(make([]uuid.UUID, left), s.keep...), wait, err
}

func (s *steps) EndRemoved(context.Context, uuid.UUID) error { s.ended++; return nil }

// removing is how many instances are closed for new sessions, as another replica reads it.
func (e gwEnv) removing(t *testing.T) int {
	t.Helper()
	return e.count(t, "SELECT count(*) FROM gateway_instance WHERE removing_at > now() - interval '30 seconds'")
}

// TestRemoveWaits: the instances are closed from the first step on, they stay until
// nothing is left to wait for, and the journal has the numbers. A pool goes as one.
func TestRemoveWaits(t *testing.T) {
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	token := e.token(t, g.ID, 0)
	a, b, c := e.enroll(t, token, "a").InstanceID, e.enroll(t, token, "b").InstanceID, e.enroll(t, token, "c").InstanceID
	s := &steps{do: func(n int, instances []uuid.UUID) (int, bool, error) {
		assert.Equal(t, []uuid.UUID{a}, instances)
		if n > 1 {
			assert.Equal(t, 1, e.removing(t), "closed since the first step")
		}
		assert.Equal(t, 3, e.count(t, "SELECT count(*) FROM gateway_instance"))
		return 4 - n, n < 3, nil
	}}
	e.gw.Sessions = s
	left, err := e.gw.DeleteInstance(e.ctx, a)
	require.NoError(t, err)
	assert.Equal(t, 1, left)
	assert.Equal(t, 1, s.ended, "what was not confirmed ends at once")
	const journal = "SELECT count(*) FROM audit_event WHERE action = $1 AND target_id = $2 AND data->>'sessions' = $3 AND data->>'sessions_unconfirmed' = $4"
	assert.Equal(t, 1, e.count(t, journal, "gateway.instance.delete", a.String(), "3", "1"))

	*s = steps{do: func(n int, instances []uuid.UUID) (int, bool, error) {
		assert.ElementsMatch(t, []uuid.UUID{b, c}, instances)
		return 2 - n, n < 2, nil
	}}
	left, err = e.gw.Delete(e.ctx, g.ID)
	require.NoError(t, err)
	assert.Zero(t, left)
	assert.Zero(t, s.ended)
	assert.Equal(t, 1, e.count(t, journal, "gateway.delete", g.ID.String(), "1", "0"))
	assert.Zero(t, e.count(t, "SELECT count(*) FROM gateway_instance"))
}

// TestRemoveFails: a removal that fails, or whose caller leaves, opens the instance again
// at once, unless another one goes on. A pool with resources ends no session.
func TestRemoveFails(t *testing.T) {
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	id := e.enroll(t, e.token(t, g.ID, 0), "a").InstanceID
	broken := errors.New("broken")
	s := &steps{do: func(n int, _ []uuid.UUID) (int, bool, error) {
		if n == 2 {
			assert.Equal(t, 1, e.removing(t))
			return 0, false, broken
		}
		return 1, true, nil
	}}
	e.gw.Sessions = s
	require.ErrorIs(t, failure(e.gw.DeleteInstance(e.ctx, id)), broken)
	assert.Zero(t, e.removing(t))

	ctx, leave := context.WithCancel(e.ctx)
	*s = steps{do: func(n int, _ []uuid.UUID) (int, bool, error) {
		if n == 2 {
			leave()
		}
		return 1, true, nil
	}}
	require.ErrorIs(t, failure(e.gw.DeleteInstance(ctx, id)), context.Canceled)
	assert.Zero(t, e.removing(t))

	*s = steps{do: func(n int, _ []uuid.UUID) (int, bool, error) {
		if n == 2 { // another one closed it meanwhile
			return 0, false, broken
		}
		return 1, true, nil
	}}
	done := make(chan error, 1)
	go func() { done <- failure(e.gw.DeleteInstance(e.ctx, id)) }()
	require.Eventually(t, func() bool {
		tag, err := e.sys.Exec(context.Background(), "UPDATE gateway_instance SET removing_at = now() + interval '1 microsecond' WHERE removing_at IS NOT NULL")
		return err == nil && tag.RowsAffected() == 1
	}, 5*time.Second, time.Millisecond)
	require.ErrorIs(t, <-done, broken)
	assert.Equal(t, 1, e.removing(t), "the mark of the other removal stays")

	e.create(t, "web", nil)
	*s = steps{do: func(int, []uuid.UUID) (int, bool, error) { return 1, true, nil }}
	require.ErrorIs(t, failure(e.gw.Delete(e.ctx, g.ID)), apperr.ErrFailedPrecondition)
	assert.Zero(t, s.n, "no session was asked to end")
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM gateway_instance"))
}

// TestRemoveInTime: gateways that never confirm hold a removal, of a whole pool too, for
// less than 10 seconds.
func TestRemoveInTime(t *testing.T) {
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	token := e.token(t, g.ID, 0)
	for _, name := range []string{"a", "b", "c"} {
		e.enroll(t, token, name)
	}
	s := &steps{do: func(int, []uuid.UUID) (int, bool, error) { return 7, true, nil }}
	e.gw.Sessions = s
	start := time.Now()
	left, err := e.gw.Delete(e.ctx, g.ID)
	require.NoError(t, err)
	assert.Equal(t, 7, left)
	assert.Greater(t, time.Since(start), 7*time.Second)
	assert.Less(t, time.Since(start), 10*time.Second)
}

// TestRemoveTwice: of two admins who remove an instance at once one does it, and the other
// reads that it is gone.
func TestRemoveTwice(t *testing.T) {
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	id := e.enroll(t, e.token(t, g.ID, 0), "a").InstanceID
	e.gw.Sessions = &steps{do: func(n int, _ []uuid.UUID) (int, bool, error) { return 0, n < 4, nil }}
	done := make(chan error, 2)
	for range 2 {
		go func() { done <- failure(e.gw.DeleteInstance(e.ctx, id)) }()
	}
	first, second := <-done, <-done
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, apperr.ErrNotFound)
	assert.Equal(t, 1, e.count(t, "SELECT count(*) FROM audit_event WHERE action = 'gateway.instance.delete'"))
}

func (e gwEnv) addSession(t *testing.T, user, pool, instance uuid.UUID) (id uuid.UUID, err error) {
	t.Helper()
	err = e.sys.QueryRow(t.Context(), `INSERT INTO session (org_id, user_id, gateway_id, gateway_instance_id, client_ip, kind)
		VALUES ($1, $2, $3, $4, '10.0.0.1', 'terminal') RETURNING id`, e.org, user, pool, instance).Scan(&id)
	return id, err
}

// TestListCountsSessions: the list says how many sessions an instance runs, also when the
// server gave them up as lost, and none of another one.
func TestListCountsSessions(t *testing.T) {
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	token := e.token(t, g.ID, 0)
	a, b := e.enroll(t, token, "a").InstanceID, e.enroll(t, token, "b").InstanceID
	user := dbtest.User(t, e.pool, e.org, "member")
	for range 3 {
		_, err := e.addSession(t, user, g.ID, a)
		require.NoError(t, err)
	}
	_, err := e.sys.Exec(t.Context(), `UPDATE session SET ended_at = now(), end_reason = 'gateway_lost', lost_at = now() WHERE id = (SELECT min(id::text)::uuid FROM session)`)
	require.NoError(t, err)
	_, err = e.sys.Exec(t.Context(), `UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = (SELECT max(id::text)::uuid FROM session)`)
	require.NoError(t, err)
	list, err := e.gw.List(e.ctx)
	require.NoError(t, err)
	got := map[uuid.UUID]int{}
	for _, in := range list[0].Instances {
		got[in.ID] = in.Sessions
	}
	assert.Equal(t, map[uuid.UUID]int{a: 2, b: 0}, got)
}

// TestAuthenticateNoInstance: the answer that there is no such instance needs a read
// database without the row: another serial or another pool is no such answer, and an
// error of the database or an emptied one is none.
func TestAuthenticateNoInstance(t *testing.T) {
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	en := e.enroll(t, e.token(t, g.ID, 0), "a")
	serial := parseCert(t, en.CertPEM).SerialNumber.Text(16)
	auth := func(ctx context.Context, pool uuid.UUID, serial string) error {
		_, err := e.gw.Authenticate(ctx, pool, en.InstanceID, serial)
		return err
	}
	require.NoError(t, auth(t.Context(), g.ID, serial))
	for _, err := range []error{auth(t.Context(), g.ID, "ff"), auth(t.Context(), uuid.New(), serial)} {
		require.ErrorIs(t, err, apperr.ErrUnauthenticated)
		require.NotErrorIs(t, err, inventory.ErrNoInstance)
	}
	require.NoError(t, failure(e.gw.DeleteInstance(e.ctx, en.InstanceID)))
	require.ErrorIs(t, auth(t.Context(), g.ID, serial), inventory.ErrNoInstance)
	_, err := e.sys.Exec(t.Context(), "DELETE FROM installation")
	require.NoError(t, err)
	err = auth(t.Context(), g.ID, serial)
	require.ErrorIs(t, err, apperr.ErrUnauthenticated)
	require.NotErrorIs(t, err, inventory.ErrNoInstance, "an emptied database")
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	_, later := e.broken(t, "InstanceExists").Authenticate(t.Context(), g.ID, en.InstanceID, serial)
	for _, err := range []error{auth(gone, g.ID, serial), later} {
		require.Error(t, err)
		require.NotErrorIs(t, err, apperr.ErrUnauthenticated, "the database did not answer")
	}
}

// broken is e.gw on a database where the query of that name fails.
func (e gwEnv) broken(t *testing.T, name string) *inventory.Gateways {
	t.Helper()
	cfg := e.pool.Config()
	cfg.ConnConfig.Tracer = failingRead{name}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return inventory.NewGateways(pool, e.ca, e.keys, "")
}

// failingRead lets the query of that name fail.
type failingRead struct{ name string }

func (f failingRead) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if !strings.Contains(q.SQL, "-- name: "+f.name+" ") {
		return ctx
	}
	ctx, cancel := context.WithCancel(ctx)
	cancel()
	return ctx
}

func (failingRead) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
