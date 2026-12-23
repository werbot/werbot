package session

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

func anyOrg(context.Context, uuid.UUID) bool { return true }

// aMinute is a time per organization that no stall of the test database uses up.
func aMinute(uuid.UUID) time.Duration { return time.Minute }

// The organization with the oldest lost session blocks, by a hook that waits
// or by a locked session row: the other one is closed in the same run, and the
// blocked one once nothing blocks it any more. Only the time of the blocked one
// is short: the other one has to succeed, on a database that may stall.
func TestEndLostBlockedOrg(t *testing.T) {
	run := func(t *testing.T, block func(t *testing.T, e env, org, session uuid.UUID) (free func())) {
		t.Helper()
		e := setup(t)
		blocked := dbtest.Org(t, e.pool)
		stuck, other := e.lostOf(t, blocked, 2*time.Hour), e.lostOf(t, e.org, time.Hour)
		free := block(t, e, blocked, stuck)
		n, err := e.svc.endLost(bg, time.Minute, func(org uuid.UUID) time.Duration {
			if org == blocked {
				return time.Second
			}
			return aMinute(org)
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.EqualValues(t, 1, n)
		assert.NotNil(t, e.ended(t, other), "the other organization")
		assert.Nil(t, e.ended(t, stuck))

		free()
		n, err = e.svc.EndLost(bg, time.Minute)
		require.NoError(t, err)
		assert.EqualValues(t, 1, n)
		assert.NotNil(t, e.ended(t, stuck), "tried again in the next run")
	}
	t.Run("waiting_hook", func(t *testing.T) {
		run(t, func(_ *testing.T, e env, org, _ uuid.UUID) func() {
			waits := true
			e.svc.AddEndHook(&fakeHook{feature: "ai_assistant", do: func(ctx context.Context, _ pgx.Tx, s sdk.SessionInfo) error {
				if waits && s.OrgID == org {
					<-ctx.Done()
				}
				return ctx.Err()
			}}, anyOrg)
			return func() { waits = false }
		})
	})
	t.Run("locked_row", func(t *testing.T) {
		run(t, func(t *testing.T, e env, _, session uuid.UUID) func() {
			tx, err := e.sys.Begin(bg)
			require.NoError(t, err)
			t.Cleanup(func() { _ = tx.Rollback(bg) })
			_, err = tx.Exec(bg, "SELECT 1 FROM session WHERE id = $1 FOR UPDATE", session)
			require.NoError(t, err)
			return func() { require.NoError(t, tx.Rollback(bg)) }
		})
	})
}

// lostMany inserts n open sessions of orgID without an instance, all started
// more than an hour ago.
func (e env) lostMany(t *testing.T, orgID uuid.UUID, n int) {
	t.Helper()
	e.exec(t, `INSERT INTO session (org_id, client_ip, started_at) SELECT $1, '10.0.0.2', now() - make_interval(hours => 1, secs => i)
		FROM generate_series(1, $2::int) i`, orgID, n)
}

// EndLost works on each organization with the deadline endLostPerOrg, one for
// all batches of the organization.
func TestEndLostPerOrgDeadline(t *testing.T) {
	e := setup(t)
	deadlines := map[uuid.UUID][]time.Time{}
	start := time.Now()
	e.svc.AddEndHook(&fakeHook{feature: "ai_assistant", do: func(ctx context.Context, _ pgx.Tx, s sdk.SessionInfo) error {
		at, ok := ctx.Deadline()
		assert.True(t, ok)
		assert.WithinRange(t, at.Add(-10*time.Second), start, time.Now(), "10 s from the start of the organization")
		deadlines[s.OrgID] = append(deadlines[s.OrgID], at)
		return nil
	}}, anyOrg)
	other := dbtest.Org(t, e.pool)
	e.lostMany(t, e.org, endLostBatch+1)
	e.lostOf(t, other, time.Hour)
	_, err := e.svc.EndLost(bg, time.Minute)
	require.NoError(t, err)
	assert.Len(t, deadlines[other], 1)
	require.Len(t, deadlines[e.org], endLostBatch+1)
	assert.Len(t, slices.Compact(deadlines[e.org]), 1, "one deadline for all batches")
	assert.True(t, deadlines[other][0].After(deadlines[e.org][0]), "a deadline of its own")
}

// An organization with more lost sessions than one transaction takes keeps
// the full batches when a later one is cut off.
func TestEndLostBatches(t *testing.T) {
	e := setup(t)
	e.lostMany(t, e.org, endLostBatch+1)
	newest := e.lostOf(t, e.org, time.Hour)
	seen, down := 0, true
	e.svc.AddEndHook(&fakeHook{feature: "ai_assistant", do: func(ctx context.Context, tx pgx.Tx, _ sdk.SessionInfo) error {
		if seen++; down && seen > endLostBatch {
			return tx.Conn().Close(ctx)
		}
		return nil
	}}, anyOrg)
	n, err := e.svc.endLost(bg, time.Minute, aMinute)
	require.Error(t, err)
	assert.EqualValues(t, endLostBatch, n)
	assert.Nil(t, e.ended(t, newest), "the oldest go first")

	down = false
	n, err = e.svc.endLost(bg, time.Minute, aMinute)
	require.NoError(t, err)
	assert.EqualValues(t, 2, n)
	assert.NotNil(t, e.ended(t, newest))
}
