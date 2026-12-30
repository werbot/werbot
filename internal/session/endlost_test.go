package session

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// oneConn is the service on a pool of one connection: whoever asks for a
// second one while a transaction holds the first waits.
func (e env) oneConn(t *testing.T) (*Service, *pgxpool.Pool) {
	t.Helper()
	cfg := e.pool.Config()
	cfg.MaxConns, cfg.MinConns = 1, 0
	pool, err := pgxpool.NewWithConfig(bg, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return New(pool), pool
}

// connFree expects a connection of pool to be free, as a source of plans
// needs one.
func connFree(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, err := pool.Exec(ctx, "SELECT 1")
	assert.NoError(t, err, "the gate is asked while a transaction holds the connection")
}

// lostOf inserts an open session of orgID without an instance, started age ago.
func (e env) lostOf(t *testing.T, orgID uuid.UUID, age time.Duration) (id uuid.UUID) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(bg, `INSERT INTO session (org_id, client_ip, started_at)
		VALUES ($1, '10.0.0.2', now() - make_interval(secs => $2)) RETURNING id`, orgID, age.Seconds()).Scan(&id))
	return id
}

// Every close path asks the grant of the session's organization, once and
// before its transaction opens: the hook runs for A and not for B, whose
// sessions end all the same.
func TestSessionEndHookByOrg(t *testing.T) {
	e := setup(t)
	f := dbtest.Seed(t, e.pool)
	svc, pool := e.oneConn(t)
	var asked []uuid.UUID
	h := &fakeHook{feature: "ai_assistant"}
	svc.AddEndHook(h, func(ctx context.Context, orgID uuid.UUID) bool {
		connFree(ctx, t, pool)
		asked = append(asked, orgID)
		return orgID == e.org
	})
	openB := func(age time.Duration) uuid.UUID {
		id := f.StartSession(t, e.pool, f.MemberID)
		e.exec(t, "UPDATE session SET started_at = now() - make_interval(secs => $2) WHERE id = $1", id, age.Seconds())
		return id
	}

	a1, b1 := e.open(t, &e.a, 0), openB(0)
	require.NoError(t, svc.End(bg, e.org, e.a, a1, "closed", nil, nil))
	require.NoError(t, svc.End(bg, f.OrgID, f.InstanceID, b1, "closed", nil, nil))
	a2, b2 := e.open(t, &e.a, 2*time.Minute), openB(2*time.Minute)
	for org, instance := range map[uuid.UUID]uuid.UUID{e.org: e.a, f.OrgID: f.InstanceID} {
		n, err := svc.EndMissing(bg, org, instance, nil, "gateway_restart")
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
	}
	a3, b3 := e.lostOf(t, e.org, time.Hour), e.lostOf(t, f.OrgID, time.Minute)
	n, err := svc.EndLost(bg, time.Minute)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)

	for _, id := range []uuid.UUID{a1, b1, a2, b2, a3, b3} {
		assert.NotNil(t, e.ended(t, id), "every session ends")
	}
	assert.Equal(t, []uuid.UUID{a1, a2, a3}, h.ids(), "the hook sees the sessions of A only")
	asks := map[uuid.UUID]int{}
	for _, org := range asked {
		asks[org]++
	}
	assert.Equal(t, map[uuid.UUID]int{e.org: 3, f.OrgID: 3}, asks, "one ask per close and organization")
}

// A session that is lost after EndLost read the organizations, in one it did
// not read, waits for the next run, which ends it with its hook.
func TestEndLostLateOrg(t *testing.T) {
	e := setup(t)
	late, lateID := dbtest.Org(t, e.pool), uuid.Nil
	h := &fakeHook{feature: "ai_assistant"}
	e.svc.AddEndHook(h, func(context.Context, uuid.UUID) bool {
		if lateID == uuid.Nil {
			lateID = e.lostOf(t, late, time.Hour)
		}
		return true
	})
	first := e.lostOf(t, e.org, time.Hour)
	for _, ended := range [][]uuid.UUID{{first}, {first, lateID}} {
		n, err := e.svc.EndLost(bg, time.Minute)
		require.NoError(t, err)
		assert.EqualValues(t, 1, n)
		if len(ended) == 2 {
			ended[1] = lateID
		}
		assert.Equal(t, ended, h.ids())
	}
	assert.NotNil(t, e.ended(t, lateID))
}

// EndLost takes the organizations in random order, so blocked ones do not keep
// the same others from their turn; a run that is stopped leaves the rest to the
// next one.
func TestEndLostRandomOrder(t *testing.T) {
	e := setup(t)
	orgs, ids := make([]uuid.UUID, 4), make([]uuid.UUID, 4)
	for i := range orgs {
		orgs[i] = dbtest.Org(t, e.pool)
		ids[i] = e.lostOf(t, orgs[i], time.Duration(i+1)*time.Hour)
	}
	var (
		stop  context.CancelFunc
		asked []uuid.UUID
		after int // the run stops with this ask
	)
	e.svc.AddEndHook(&fakeHook{feature: "ai_assistant"}, func(_ context.Context, orgID uuid.UUID) bool {
		if asked = append(asked, orgID); len(asked) == after {
			stop()
		}
		return true
	})
	run := func(stopAt int) (int64, error) {
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		asked, after, stop = nil, stopAt, cancel
		return e.svc.EndLost(ctx, time.Minute)
	}

	// no session ends in a run stopped with its first organization; 100 runs
	// leave one of four without a first turn once in 10^12
	first := map[uuid.UUID]bool{}
	for range 100 {
		n, err := run(1)
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, n)
		if first[asked[0]] = true; len(first) == len(orgs) {
			break
		}
	}
	assert.Len(t, first, len(orgs), "every organization gets the first turn")

	n, err := run(2)
	require.ErrorIs(t, err, context.Canceled)
	assert.EqualValues(t, 1, n)
	require.Len(t, asked, 2, "nothing is asked once the run stopped")
	assert.NotNil(t, e.ended(t, ids[slices.Index(orgs, asked[0])]))

	n, err = run(0)
	require.NoError(t, err)
	assert.EqualValues(t, 3, n)
	for _, id := range ids {
		assert.NotNil(t, e.ended(t, id))
	}
}

// An organization whose sessions cannot be closed does not keep those of
// another one open.
func TestEndLostErrorPerOrg(t *testing.T) {
	e := setup(t)
	broken := dbtest.Org(t, e.pool)
	stuck, other := e.lostOf(t, broken, 2*time.Hour), e.lostOf(t, e.org, time.Hour)
	down := true
	e.svc.AddEndHook(&fakeHook{feature: "ai_assistant", do: func(ctx context.Context, tx pgx.Tx, s sdk.SessionInfo) error {
		if down && s.OrgID == broken { // the connection goes with the transaction
			return tx.Conn().Close(ctx)
		}
		return nil
	}}, func(context.Context, uuid.UUID) bool { return true })
	n, err := e.svc.EndLost(bg, time.Minute)
	require.Error(t, err)
	assert.EqualValues(t, 1, n)
	assert.NotNil(t, e.ended(t, other))
	assert.Nil(t, e.ended(t, stuck))

	down = false
	n, err = e.svc.EndLost(bg, time.Minute)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n, "the next run ends it")
	assert.NotNil(t, e.ended(t, stuck))
}
