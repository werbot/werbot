package inventory_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// history gives instance ended sessions and one of each kind that keeps it: those whose
// gateway may still send something.
func (e gwEnv) history(t *testing.T, pool, instance uuid.UUID, ended int) (keep []uuid.UUID) {
	t.Helper()
	user := dbtest.User(t, e.pool, e.org, "member")
	add := func(set string) uuid.UUID {
		id, err := e.addSession(t, user, pool, instance)
		require.NoError(t, err)
		_, err = e.sys.Exec(t.Context(), "UPDATE session SET ended_at = now() - interval '2 hours', end_reason = 'closed' WHERE id = $1", id)
		require.NoError(t, err)
		_, err = e.sys.Exec(t.Context(), set, id)
		require.NoError(t, err)
		return id
	}
	for range ended {
		add("UPDATE session SET command = 'ended' WHERE id = $1")
	}
	add("INSERT INTO recording (session_id, org_id, store, verified_at) SELECT id, org_id, 'fs', now() FROM session WHERE id = $1")
	for _, set := range []string{
		"UPDATE session SET ended_at = NULL, end_reason = NULL WHERE id = $1",
		"UPDATE session SET end_reason = 'gateway_lost', lost_at = ended_at WHERE id = $1",
		"UPDATE session SET end_reason = 'gateway_lost' WHERE id = $1",
		"UPDATE session SET ended_at = now() - interval '59 minutes' WHERE id = $1",
		"INSERT INTO recording (session_id, org_id, store) SELECT id, org_id, 'fs' FROM session WHERE id = $1",
	} {
		keep = append(keep, add(set))
	}
	return keep
}

// has are the sessions of instance.
func (e gwEnv) has(t *testing.T, instance uuid.UUID) (ids []uuid.UUID) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT array_agg(id) FROM session WHERE gateway_instance_id = $1", instance).Scan(&ids))
	return ids
}

// TestRemoveClearsInPortions: a removal that breaks has cleared only sessions that are
// over for good; the next one goes on. The rest goes with the instance.
func TestRemoveClearsInPortions(t *testing.T) {
	e := gwSetup(t)
	e.gw.SetPortion(2)
	g := e.newPool(t, "edge")
	token := e.token(t, g.ID, 0)
	id, other := e.enroll(t, token, "a").InstanceID, e.enroll(t, token, "b").InstanceID
	keep := e.history(t, g.ID, id, 6)
	e.history(t, g.ID, other, 1)

	left := []int{}
	ctx, leave := context.WithCancel(e.ctx)
	e.gw.Sessions = &steps{do: func(n int, _ []uuid.UUID) (int, bool, error) {
		left = append(left, len(e.has(t, id)))
		if n == 3 {
			leave()
		}
		return 0, false, nil
	}}
	require.ErrorIs(t, failure(e.gw.DeleteInstance(ctx, id)), context.Canceled)
	assert.Equal(t, []int{12, 10, 8}, left, "two in each step")
	assert.Zero(t, e.removing(t))
	assert.Len(t, e.has(t, id), 8)

	e.gw.Sessions = &steps{do: func(n int, _ []uuid.UUID) (int, bool, error) {
		if n == 6 {
			assert.ElementsMatch(t, keep, e.has(t, id), "nothing else to clear")
		}
		return 0, n < 6, nil
	}}
	require.NoError(t, failure(e.gw.DeleteInstance(e.ctx, id)))
	assert.Empty(t, e.has(t, id))
	assert.Len(t, e.has(t, other), 7, "of another instance")
	assert.Equal(t, 19, e.count(t, "SELECT count(*) FROM session"))
}

// TestRemoveKeepsUnfinished: a session that the removal waits for keeps its instance, also
// when no row of a recording says so: else the gateway could not send it, and the next step
// would not count it.
func TestRemoveKeepsUnfinished(t *testing.T) {
	e := gwSetup(t)
	g := e.newPool(t, "edge")
	id := e.enroll(t, e.token(t, g.ID, 0), "a").InstanceID
	kept := e.history(t, g.ID, id, 3)
	var waited uuid.UUID
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT id FROM session WHERE command = 'ended' LIMIT 1").Scan(&waited))
	broken := errors.New("broken")
	e.gw.Sessions = &steps{keep: []uuid.UUID{waited}, do: func(n int, _ []uuid.UUID) (int, bool, error) {
		if n == 3 {
			return 0, false, broken
		}
		return 0, true, nil
	}}
	require.ErrorIs(t, failure(e.gw.DeleteInstance(e.ctx, id)), broken)
	assert.ElementsMatch(t, append(kept, waited), e.has(t, id))
}

// TestRemoveManySessions: when the portions are not through in time, the removal says so
// within 10 seconds and the instance takes sessions again.
func TestRemoveManySessions(t *testing.T) {
	e := gwSetup(t)
	e.gw.SetPortion(1)
	g := e.newPool(t, "edge")
	id := e.enroll(t, e.token(t, g.ID, 0), "a").InstanceID
	e.history(t, g.ID, id, 5)
	e.gw.Sessions = &steps{do: func(n int, _ []uuid.UUID) (int, bool, error) {
		if n < 4 {
			time.Sleep(2700 * time.Millisecond)
		}
		return 0, false, nil
	}}
	start := time.Now()
	require.ErrorIs(t, failure(e.gw.DeleteInstance(e.ctx, id)), apperr.ErrUnavailable)
	assert.Less(t, time.Since(start), 10*time.Second)
	assert.Zero(t, e.removing(t))
	assert.Len(t, e.has(t, id), 9, "two portions stay done")
	require.NoError(t, failure(e.gw.DeleteInstance(e.ctx, id)))
}

// TestGCClearsInPortions: a run that breaks leaves less for the next one, and the sessions
// of an instance that is not expired keep it.
func TestGCClearsInPortions(t *testing.T) {
	e := gwSetup(t)
	e.gw.SetPortion(2)
	g := e.newPool(t, "edge")
	stale, fresh := dbtest.Instance(t, e.pool, e.org, g.ID), dbtest.Instance(t, e.pool, e.org, g.ID)
	keep := e.history(t, g.ID, stale, 6)
	e.history(t, g.ID, fresh, 3)
	_, err := e.sys.Exec(t.Context(), "UPDATE gateway_instance SET cert_expires_at = now() - interval '25 hours' WHERE id = $1", stale)
	require.NoError(t, err)

	broken := e.broken(t, "DeleteExpiredInstances")
	broken.SetPortion(2)
	_, _, err = broken.GC(t.Context())
	require.Error(t, err)
	assert.Len(t, e.has(t, stale), 6, "three portions stay done")
	assert.Subset(t, e.has(t, stale), keep)
	n, _, err := e.gw.GC(t.Context())
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	assert.Empty(t, e.has(t, stale))
	assert.Len(t, e.has(t, fresh), 9)
}
