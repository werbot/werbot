package session_test

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

func (e recEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(t.Context(), sql, args...)
	require.NoError(t, err)
}

// recorded inserts a recording of one chunk for a session of f that ended ago.
func (e recEnv) recorded(t *testing.T, f dbtest.Fixture, ago string) uuid.UUID {
	t.Helper()
	sid := f.StartSession(t, e.pool, f.MemberID)
	e.exec(t, "UPDATE session SET ended_at = now() - $2::interval, end_reason = 'closed' WHERE id = $1", sid, ago)
	e.exec(t, "INSERT INTO recording (session_id, org_id, store, chunks) VALUES ($1, $2, 'fs', 1)", sid, f.OrgID)
	_, err := e.store.Put(t.Context(), f.OrgID, sid, 0, []byte("x"))
	require.NoError(t, err)
	return sid
}

func (e recEnv) kept(t *testing.T, org, sid uuid.UUID) bool {
	t.Helper()
	var ok bool
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM recording WHERE session_id = $1)", sid).Scan(&ok))
	_, err := e.store.Get(t.Context(), org, sid, 0, "")
	assert.Equal(t, ok, err == nil, "row and objects go together")
	return ok
}

// TestRecordingRetention: only recordings of sessions that ended more than
// their organization's recording_retention ago go, objects and row; the
// session stays, replay answers 404 and one recording.retention is written.
func TestRecordingRetention(t *testing.T) {
	e, _ := finishedEnv(t) // 3 chunks of e.sid
	b := dbtest.Seed(t, e.pool)
	e.exec(t, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", e.f.OrgID)
	e.exec(t, "UPDATE session SET ended_at = now() - interval '2 days', end_reason = 'closed' WHERE id = $1", e.sid)
	young := e.recorded(t, e.f, "1 hour")
	otherOrg := e.recorded(t, b, "30 days") // retention NULL: forever

	n, err := session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(e.store, "fs"), e.keys, nil, nil, time.Now(), nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, e.hasRecording(t))
	for seq := range 3 {
		_, err := e.store.Get(t.Context(), e.f.OrgID, e.sid, seq, "")
		require.ErrorIs(t, err, fs.ErrNotExist)
	}
	var sessions int
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM session WHERE id = $1", e.sid).Scan(&sessions))
	assert.Equal(t, 1, sessions, "the session stays")
	assert.True(t, e.kept(t, e.f.OrgID, young))
	assert.True(t, e.kept(t, b.OrgID, otherOrg))
	assert.Equal(t, http.StatusNotFound, e.replay(t, e.as(e.f.OwnerID), castPath(e.sid)).Code)

	var data []map[string]any
	require.NoError(t, e.sys.QueryRow(t.Context(),
		`SELECT coalesce(jsonb_agg(data), '[]') FROM audit_event
		 WHERE org_id = $1 AND action = 'recording.retention' AND actor_kind = 'system'`, e.f.OrgID).Scan(&data))
	require.Len(t, data, 1)
	assert.EqualValues(t, 1, data[0]["count"])
	assert.NotEmpty(t, data[0]["before"])

	n, err = session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(e.store, "fs"), e.keys, nil, nil, time.Now(), nil)
	require.NoError(t, err)
	assert.Zero(t, n, "a second pass finds nothing")
}

type deleteFails struct{ session.RecordingStore }

func (deleteFails) Delete(context.Context, uuid.UUID, uuid.UUID, []recordings.Object) error {
	return errors.New("store down")
}

// TestRecordingRetentionStoreError: a recording whose objects cannot be
// deleted keeps its row, and the pass fails so River retries it.
func TestRecordingRetentionStoreError(t *testing.T) {
	e, _ := finishedEnv(t)
	e.exec(t, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", e.f.OrgID)
	e.exec(t, "UPDATE session SET ended_at = now() - interval '2 days', end_reason = 'closed' WHERE id = $1", e.sid)
	n, err := session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(deleteFails{e.store}, "fs"), e.keys, nil, nil, time.Now(), nil)
	require.Error(t, err)
	assert.Zero(t, n)
	assert.True(t, e.kept(t, e.f.OrgID, e.sid))
}

// failFirstOrg fails every Delete of the first organization it is asked for.
type failFirstOrg struct {
	session.RecordingStore
	org uuid.UUID
}

func (s *failFirstOrg) Delete(ctx context.Context, org, sess uuid.UUID, objects []recordings.Object) error {
	if s.org == uuid.Nil {
		s.org = org
	}
	if org == s.org {
		return errors.New("store down")
	}
	return s.RecordingStore.Delete(ctx, org, sess, objects)
}

// TestRecordingRetentionOrgErrorContinues: a store error of one
// organization fails the pass but does not stop the others.
func TestRecordingRetentionOrgErrorContinues(t *testing.T) {
	e := newRecEnv(t)
	b := dbtest.Seed(t, e.pool)
	sids := map[uuid.UUID]uuid.UUID{}
	for _, f := range []dbtest.Fixture{e.f, b} {
		e.exec(t, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", f.OrgID)
		sids[f.OrgID] = e.recorded(t, f, "2 days")
	}
	store := &failFirstOrg{RecordingStore: e.store}

	n, err := session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(store, "fs"), e.keys, nil, nil, time.Now(), nil)
	require.ErrorContains(t, err, "store down")
	assert.Equal(t, 1, n)
	for org, sid := range sids {
		assert.Equal(t, org == store.org, e.kept(t, org, sid), "only the failing organization keeps its recording")
	}
}

// TestRegisterRecordingJobs: recording.retention is a periodic job in the queue of
// recordings.
func TestRegisterRecordingJobs(t *testing.T) {
	pool, _ := dbtest.New(t)
	workers := river.NewWorkers()
	c, err := jobs.NewClient(pool, workers, session.RegisterRecordingJobs(workers, pool, nil, nil, nil, nil, nil, slog.New(slog.DiscardHandler)), nil)
	require.NoError(t, err)
	assert.True(t, c.PeriodicJobs().RemoveByID("recording.retention"))
	assert.Equal(t, "recording.retention", session.RecordingRetentionArgs{}.Kind())
	assert.Equal(t, jobs.QueueRecordings, session.RecordingRetentionArgs{}.InsertOpts().Queue)
}

// expiredMany gives 250 ended sessions of the organization a recording older than its retention.
func (e recEnv) expiredMany(t *testing.T) {
	t.Helper()
	e.exec(t, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", e.f.OrgID)
	e.exec(t, `WITH s AS (
		INSERT INTO session (org_id, client_ip, kind, ended_at, end_reason)
		SELECT $1, '10.0.0.1', 'terminal', now() - interval '2 days' - make_interval(secs => g % 7), 'closed'
		FROM generate_series(1, 250) g RETURNING id, org_id)
		INSERT INTO recording (session_id, org_id, store) SELECT id, org_id, 'fs' FROM s`, e.f.OrgID)
}

func (e recEnv) retentionCounts(t *testing.T) (counts []int, rows int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(),
		"SELECT coalesce(array_agg((data->>'count')::int ORDER BY created_at, id), '{}') FROM audit_event WHERE org_id = $1 AND action = 'recording.retention'",
		e.f.OrgID).Scan(&counts))
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM recording WHERE org_id = $1", e.f.OrgID).Scan(&rows))
	return counts, rows
}

// TestRecordingRetentionPages (Ruling T9-d): every page of 100 is committed
// with its own recording.retention event.
func TestRecordingRetentionPages(t *testing.T) {
	e := newRecEnv(t)
	e.expiredMany(t)
	n, err := session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(e.store, "fs"), e.keys, nil, nil, time.Now(), nil)
	require.NoError(t, err)
	assert.Equal(t, 250, n)
	counts, rows := e.retentionCounts(t)
	assert.Equal(t, []int{100, 100, 50}, counts)
	assert.Zero(t, rows)
}

// cancelAfter cancels the pass on the Delete after the first after ones.
type cancelAfter struct {
	session.RecordingStore
	after  int
	n      int
	cancel context.CancelFunc
}

func (s *cancelAfter) Delete(ctx context.Context, org, sess uuid.UUID, objects []recordings.Object) error {
	if s.n++; s.n > s.after {
		s.cancel()
		return ctx.Err()
	}
	return s.RecordingStore.Delete(ctx, org, sess, objects)
}

// TestRecordingRetentionCancelKeepsPages (Ruling T9-d): a pass canceled in
// its second page keeps the first page deleted; the next pass finishes.
func TestRecordingRetentionCancelKeepsPages(t *testing.T) {
	e := newRecEnv(t)
	e.expiredMany(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	n, err := session.ApplyRecordingRetention(ctx, e.pool, session.StaticStores(&cancelAfter{RecordingStore: e.store, after: 110, cancel: cancel}, "fs"), e.keys, nil, nil, time.Now(), nil)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 100, n)
	counts, rows := e.retentionCounts(t)
	assert.Equal(t, []int{100}, counts)
	assert.Equal(t, 150, rows)

	n, err = session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(e.store, "fs"), e.keys, nil, nil, time.Now(), nil)
	require.NoError(t, err)
	assert.Equal(t, 150, n)
	_, rows = e.retentionCounts(t)
	assert.Zero(t, rows)
}
