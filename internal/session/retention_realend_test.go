package session_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

const month = 31 * 24 * time.Hour

// windowHold holds the recordings of org that overlap [from, to), by the times that the
// core gives a hook.
type windowHold struct {
	fakeHook
	org      uuid.UUID
	from, to time.Time
}

func (h *windowHold) Held(_ context.Context, r recordings.Recording) (bool, error) {
	return r.OrgID == h.org && h.from.Before(r.EndedAt) && h.to.After(r.StartedAt), nil
}

// clock is the time of the database, with some time before and after it.
func (e recEnv) clock(t *testing.T) (now time.Time) {
	t.Helper()
	time.Sleep(10 * time.Millisecond)
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT clock_timestamp()").Scan(&now))
	time.Sleep(10 * time.Millisecond)
	return now
}

// lost ends the session of e as the server does when its gateway is silent. The gateway is
// back then and does not run it any more, so it is over.
func (e recEnv) lost(t *testing.T) {
	t.Helper()
	e.exec(t, "UPDATE gateway_instance SET last_seen_at = now() - interval '3 minutes' WHERE id = $1", e.f.InstanceID)
	n, err := session.New(e.pool).EndLost(t.Context(), 2*time.Minute)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	e.exec(t, "UPDATE session SET lost_at = NULL WHERE id = $1", e.sid)
}

func (e recEnv) keep30Days(t *testing.T, orgs ...uuid.UUID) {
	t.Helper()
	e.exec(t, "UPDATE org_setting SET recording_retention = '30 days' WHERE org_id = ANY($1)", orgs)
}

// inAMonth runs the retention as it runs in a month from now.
func (e recEnv) inAMonth(t *testing.T, store session.RecordingStore, locks *session.Locks) int {
	t.Helper()
	n, err := session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(store, "fs"), e.keys, locks, nil, time.Now().Add(month), nil)
	require.NoError(t, err)
	return n
}

// TestRetentionHoldAfterLostGateway: a session goes on after the server ended it because
// its gateway was silent, and the rest of the recording comes later. A legal hold covers
// the recording up to its last data, and to any time while it is not finished. One
// that begins later, or that is over before the session began, does not. The recording of
// B goes by its age.
func TestRetentionHoldAfterLostGateway(t *testing.T) {
	for name, tc := range map[string]struct {
		finish bool
		window func(start, lost, end time.Time) (from, to time.Time)
		held   bool
	}{
		"from before the end of the session":  {true, func(start, lost, _ time.Time) (time.Time, time.Time) { return start, lost }, true},
		"of the time after it":                {true, func(_, lost, end time.Time) (time.Time, time.Time) { return lost, end }, true},
		"after the last data":                 {true, func(_, _, end time.Time) (time.Time, time.Time) { return end, end.Add(month) }, false},
		"before the session":                  {true, func(start, _, _ time.Time) (time.Time, time.Time) { return start.Add(-month), start }, false},
		"not finished, after the last chunk":  {false, func(_, _, end time.Time) (time.Time, time.Time) { return end, end.Add(month) }, true},
		"not finished, before the session":    {false, func(start, _, _ time.Time) (time.Time, time.Time) { return start.Add(-month), start }, false},
		"not finished, from the time of loss": {false, func(_, lost, end time.Time) (time.Time, time.Time) { return lost, end }, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRecEnv(t)
			b := dbtest.Seed(t, e.pool)
			e.keep30Days(t, e.f.OrgID, b.OrgID)
			ofB := e.recorded(t, b, "1 hour")
			e.exec(t, "UPDATE session SET started_at = now() - interval '1 hour' WHERE id = $1", e.sid)
			var start time.Time
			require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT started_at FROM session WHERE id = $1", e.sid).Scan(&start))
			gz, hashes := makeChunks(t, 2)
			require.NoError(t, e.ingest(t, 0, hashes[0], gz[0]))
			e.lost(t)
			lost := e.clock(t)
			require.NoError(t, e.ingest(t, 1, hashes[1], gz[1]))
			if tc.finish {
				require.NoError(t, e.finish(t, 2, sumLen(gz), hashes[1]))
			}
			hold := &windowHold{org: e.f.OrgID}
			hold.from, hold.to = tc.window(start, lost, e.clock(t))
			locks := session.NewLocks()
			locks.Add(hold, off)

			found, err := e.rec.Find(t.Context(), e.f.OrgID, recordings.Filter{SessionIDs: []uuid.UUID{e.sid}, From: hold.from, To: hold.to})
			require.NoError(t, err)
			assert.Equal(t, tc.held && tc.finish, len(found) == 1, "what the hold finds when it is set")
			for _, r := range found {
				assert.True(t, r.EndedAt.After(lost), "the end that a lock hook gets")
			}
			e.inAMonth(t, e.store, locks)
			assert.Equal(t, tc.held, e.hasRecording(t))
			assert.False(t, e.kept(t, b.OrgID, ofB), "B goes by its age")
		})
	}
}
