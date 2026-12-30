package session_test

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
)

const (
	sessionLost = "UPDATE session SET ended_at = now(), end_reason = 'gateway_lost', lost_at = now() WHERE id = $1"
	sessionOpen = "UPDATE session SET ended_at = NULL, end_reason = NULL, lost_at = NULL WHERE id = $1"
)

// TestRetentionWhileSessionMayRun: a recording is not due, by its age or by a date, while
// its session goes on or may do so on a gateway that is away. The session that comes back
// goes on in the same recording. The recording goes once the session is over, or the
// instance is deleted, which cannot come back.
func TestRetentionWhileSessionMayRun(t *testing.T) {
	for _, date := range []string{"NULL", "now() + interval '1 day'"} {
		r := newHoldRig(t)
		gz, hashes := makeChunks(t, 2)
		require.NoError(t, r.ingest(t, 0, hashes[0], gz[0]))
		r.exec(t, "UPDATE recording SET retain_until = "+date)
		assert.Zero(t, r.inAMonth(t, r.store, r.locks), "open")
		r.exec(t, sessionLost, r.sid)
		assert.Zero(t, r.inAMonth(t, r.store, r.locks), "lost")

		_, err := session.New(r.pool).Settle(t.Context(), r.f.OrgID, r.f.InstanceID, []uuid.UUID{r.sid})
		require.NoError(t, err)
		require.NoError(t, r.ingest(t, 1, hashes[1], gz[1]))
		assert.Zero(t, r.inAMonth(t, r.store, r.locks), "it is back")
		assert.True(t, r.hasRecording(t))

		r.exec(t, sessionLost, r.sid)
		r.exec(t, "DELETE FROM gateway_instance WHERE id = $1", r.f.InstanceID)
		assert.Equal(t, 1, r.inAMonth(t, r.store, r.locks), "nobody runs it any more")
	}
}

// TestRetentionSessionBackMeanwhile: a session that is open again after the page was read
// keeps its recording, and no object goes.
func TestRetentionSessionBackMeanwhile(t *testing.T) {
	for _, now := range []string{sessionOpen, sessionLost} {
		r := newHoldRig(t)
		gz, hashes := makeChunks(t, 2)
		require.NoError(t, r.ingest(t, 0, hashes[0], gz[0]))
		r.lost(t)
		r.asked = func() { r.exec(t, now, r.sid) }
		store := &deleteLog{RecordingStore: r.store}
		assert.Zero(t, r.inAMonth(t, store, r.locks))
		assert.Empty(t, store.objects)
		deleting, incomplete := r.marks(t)
		assert.False(t, deleting || incomplete)
		require.NoError(t, r.ingest(t, 1, hashes[1], gz[1]))
	}
}

// TestRetentionStaleMarkOfOpenSession: the mark that a pass left goes from the recording of
// a session that is open again, so that its gateway can send the rest, also when a date for
// the deletion has passed.
func TestRetentionStaleMarkOfOpenSession(t *testing.T) {
	for _, state := range []string{sessionOpen, sessionLost} {
		r := newHoldRig(t)
		gz, hashes := makeChunks(t, 2)
		require.NoError(t, r.ingest(t, 0, hashes[0], gz[0]))
		r.exec(t, "UPDATE recording SET deleting_at = now(), retain_until = now()")
		r.exec(t, state, r.sid)
		r.later(t)
		assert.Zero(t, r.inAMonth(t, r.store, r.locks))
		deleting, incomplete := r.marks(t)
		assert.False(t, deleting || incomplete)
		require.NoError(t, r.ingest(t, 1, hashes[1], gz[1]))
	}
}

// TestRetentionAgeFromFinish: the age of a recording counts from its finish when that came
// after the end of its session, else from the end.
func TestRetentionAgeFromFinish(t *testing.T) {
	e := newRecEnv(t)
	e.keep30Days(t, e.f.OrgID)
	late, old, unfinished := e.recorded(t, e.f, "40 days"), e.recorded(t, e.f, "40 days"), e.recorded(t, e.f, "40 days")
	e.exec(t, "UPDATE recording SET verified_at = now() - interval '20 days' WHERE session_id = $1", late)
	e.exec(t, "UPDATE recording SET verified_at = now() - interval '41 days' WHERE session_id = $1", old)
	n, err := session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(e.store, "fs"), e.keys, session.NewLocks(), nil, time.Now(), nil)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	assert.True(t, e.kept(t, e.f.OrgID, late))
	assert.False(t, e.kept(t, e.f.OrgID, old) || e.kept(t, e.f.OrgID, unfinished))
}

// TestRetentionRealEndMeanwhile: the end that a gateway reports after the page was read
// starts the age of the recording anew: it stays.
func TestRetentionRealEndMeanwhile(t *testing.T) {
	r := newHoldRig(t)
	gz, hashes := makeChunks(t, 1)
	require.NoError(t, r.ingest(t, 0, hashes[0], gz[0]))
	r.lost(t)
	r.exec(t, "UPDATE session SET ended_at = now() - interval '40 days' WHERE id = $1", r.sid)
	pass := func() int {
		n, err := session.ApplyRecordingRetention(t.Context(), r.pool, session.StaticStores(r.store, "fs"), r.keys, r.locks, nil, time.Now(), nil)
		require.NoError(t, err)
		return n
	}
	r.asked = func() {
		require.NoError(t, session.New(r.pool).End(t.Context(), r.f.OrgID, r.f.InstanceID, r.sid, "closed", nil, nil))
	}
	assert.Zero(t, pass())
	assert.True(t, r.kept(t, r.f.OrgID, r.sid))
	r.exec(t, "UPDATE session SET ended_at = now() - interval '40 days' WHERE id = $1", r.sid)
	assert.Equal(t, 1, pass(), "control")
}
