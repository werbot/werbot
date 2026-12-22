package session_test

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// retentionEvent is the data of the org's recording.retention events.
func (e recEnv) retentionEvents(t *testing.T, org uuid.UUID) []map[string]any {
	t.Helper()
	var data []map[string]any
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT coalesce(jsonb_agg(data ORDER BY created_at, id), '[]') FROM audit_event
		WHERE org_id = $1 AND action = 'recording.retention'`, org).Scan(&data))
	return data
}

// skipped is the werbot_recording_retention_skipped_total line of reason in reg.
func skipped(t *testing.T, reg *metrics.Registry, reason string) string {
	t.Helper()
	w := httptest.NewRecorder()
	reg.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for line := range strings.Lines(w.Body.String()) {
		if strings.HasPrefix(line, `werbot_recording_retention_skipped_total{reason="`+reason+`"}`) {
			return strings.TrimSpace(line)
		}
	}
	return ""
}

// expire ends the session of e two days ago with retain_until, or with the
// organization's retention elapsed when until is nil.
func (e *lockEnv) expire(t *testing.T, until *time.Time) {
	t.Helper()
	e.exec(t, "UPDATE session SET ended_at = now() - interval '2 days', end_reason = 'closed' WHERE id = $1", e.sid)
	e.exec(t, "UPDATE recording SET retain_until = $2 WHERE session_id = $1", e.sid, until)
}

func (e *lockEnv) retention(t *testing.T, store session.RecordingStore, reg *metrics.Registry) (int, error) {
	t.Helper()
	return session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(store, "fs"), e.keys, e.locks, nil, time.Now(), reg)
}

func TestRetentionByRule(t *testing.T) {
	t.Run("rule expired, organization keeps forever", func(t *testing.T) {
		e := newLockEnv(t)
		e.finished(t)
		past := time.Now().Add(-time.Hour)
		e.expire(t, &past)
		store := &deleteLog{RecordingStore: e.mem}
		n, err := e.retention(t, store, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, n)
		assert.False(t, e.hasRecording(t))
		assert.Equal(t, []recordings.Object{
			{Key: session.ChunkKey(e.f.OrgID, e.sid, 0), Version: "1"}, {Key: session.ChunkKey(e.f.OrgID, e.sid, 1), Version: "2"},
			{Key: session.ChunkKey(e.f.OrgID, e.sid, 2), Version: "3"}, {Key: session.ManifestKey(e.f.OrgID, e.sid), Version: "4"},
			{Key: session.ChunkKey(e.f.OrgID, e.sid, 3)}, // a rolled-back ingest's chunk, by key
		}, store.objects, "the exact versions of the recording")
	})
	t.Run("rule not expired, organization retention elapsed", func(t *testing.T) {
		e := newLockEnv(t)
		e.finished(t)
		e.exec(t, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", e.f.OrgID)
		e.expire(t, nil)
		n, err := e.retention(t, e.mem, nil)
		require.NoError(t, err)
		require.Equal(t, 1, n, "positive control: the organization's retention deletes")

		e2 := newLockEnv(t)
		e2.finished(t)
		e2.exec(t, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", e2.f.OrgID)
		future := time.Now().Add(time.Hour)
		e2.expire(t, &future)
		store := &deleteLog{RecordingStore: e2.mem}
		n, err = e2.retention(t, store, nil)
		require.NoError(t, err)
		assert.Zero(t, n)
		assert.True(t, e2.hasRecording(t), "a rule keeps the recording past the organization's retention")
		assert.Empty(t, store.objects, "no store call")
	})
}

func TestRetentionSkipsHeld(t *testing.T) {
	for name, tc := range map[string]struct {
		hook   *fakeHook
		reason string
	}{
		"held without the grant": {&fakeHook{held: true}, "held"},
		"held error":             {&fakeHook{heldErr: errors.New("db down")}, "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newLockEnv(t)
			e.locks.Add(tc.hook, off)
			e.finished(t)
			e.lockJob(t, "completed") // until then the recording is not due
			past := time.Now().Add(-time.Hour)
			e.expire(t, &past)
			store, reg := &deleteLog{RecordingStore: e.mem}, metrics.NewRegistry()
			n, err := e.retention(t, store, reg)
			require.NoError(t, err, "a hold is no failure of the pass")
			assert.Zero(t, n)
			assert.True(t, e.hasRecording(t))
			assert.Empty(t, store.objects, "no store call")
			assert.Equal(t, 1, tc.hook.helds)
			ev := e.retentionEvents(t, e.f.OrgID)
			require.Len(t, ev, 1)
			assert.EqualValues(t, 0, ev[0]["count"])
			assert.EqualValues(t, 1, ev[0][tc.reason])
			assert.Equal(t, `werbot_recording_retention_skipped_total{reason="`+tc.reason+`"} 1`, skipped(t, reg, tc.reason))

			tc.hook.held, tc.hook.heldErr = false, nil
			n, err = e.retention(t, store, reg)
			require.NoError(t, err)
			assert.Equal(t, 1, n, "released: the next pass deletes it")
		})
	}
}

// failFirst fails the first Delete with AccessDenied.
type failFirst struct {
	session.RecordingStore
	once sync.Once
	sid  uuid.UUID
}

func (s *failFirst) Delete(ctx context.Context, org, sess uuid.UUID, objects []recordings.Object) error {
	var fail bool
	s.once.Do(func() { fail, s.sid = true, sess })
	if fail {
		return errors.New("recstore: delete " + objects[0].Key + ": AccessDenied")
	}
	return s.RecordingStore.Delete(ctx, org, sess, objects)
}

func TestRetentionContinuesAfterFailure(t *testing.T) {
	e := newRecEnv(t)
	e.exec(t, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", e.f.OrgID)
	e.exec(t, `WITH s AS (
		INSERT INTO session (org_id, client_ip, kind, ended_at, end_reason)
		SELECT $1, '10.0.0.1', 'terminal', now() - interval '2 days' - make_interval(secs => g), 'closed'
		FROM generate_series(1, 150) g RETURNING id, org_id)
		INSERT INTO recording (session_id, org_id, store) SELECT id, org_id, 'fs' FROM s`, e.f.OrgID)
	store, reg := &failFirst{RecordingStore: e.store}, metrics.NewRegistry()

	n, err := session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(store, "fs"), e.keys, nil, nil, time.Now(), reg)
	require.ErrorContains(t, err, "AccessDenied", "the pass reports the failure for a retry")
	assert.Equal(t, 149, n, "the walk goes on after the failure")
	_, rows := e.retentionCounts(t)
	assert.Equal(t, 1, rows)
	assert.Equal(t, `werbot_recording_retention_skipped_total{reason="failed"} 1`, skipped(t, reg, "failed"))
	var failed int
	require.NoError(t, e.sys.QueryRow(t.Context(), `SELECT coalesce(sum((data->>'failed')::int), 0) FROM audit_event
		WHERE org_id = $1 AND action = 'recording.retention'`, e.f.OrgID).Scan(&failed))
	assert.Equal(t, 1, failed)

	n, err = session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(store, "fs"), e.keys, nil, nil, time.Now(), reg)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the next pass tries it again")
	assert.True(t, e.hasNoRecording(t, store.sid))
}

func (e recEnv) hasNoRecording(t *testing.T, sid uuid.UUID) bool {
	t.Helper()
	var ok bool
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT NOT EXISTS (SELECT 1 FROM recording WHERE session_id = $1)", sid).Scan(&ok))
	return ok
}
