package orglife

import (
	"bytes"
	"context"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertest"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/tenancy"
)

// fakeRecordings stands for session.Recordings; internal/app tests the real one.
type fakeRecordings struct {
	mu     sync.Mutex
	chunks map[uuid.UUID][]string
	fail   map[uuid.UUID]error              // of Chunks, after the first chunk
	before func(context.Context, uuid.UUID) // of each Chunks
}

func (f *fakeRecordings) of(id uuid.UUID) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.chunks[id], f.fail[id]
}

func (f *fakeRecordings) ManifestBody(_ context.Context, _, id uuid.UUID) ([]byte, error) {
	chunks, _ := f.of(id)
	if chunks == nil {
		return nil, apperr.ErrNotFound
	}
	return recordingManifest(id, chunks...), nil
}

func (f *fakeRecordings) Chunks(ctx context.Context, _, id uuid.UUID, fn func(int, []byte) error) error {
	if f.before != nil {
		f.before(ctx, id)
	}
	chunks, fail := f.of(id)
	if fail != nil {
		return chunksOf(fail, chunks[0])(fn)
	}
	return chunksOf(ctx.Err(), chunks...)(fn)
}

// syncLog is a log that several goroutines write.
type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// jobRig is a storesRig whose organizations have an export to make; the tenants
// bring an open session with an unfinished recording, and an older export, and get
// the data key that this one names: without it that key would count as lost.
type jobRig struct {
	*storesRig
	rec      *fakeRecordings
	log      *syncLog
	dataDir  string
	ofA, ofB ExportArgs
	stateOfB string // of the last look
	worker   *Exports
	river    *river.Client[pgx.Tx] // takes the jobs of worker and runs none
}

func newJobRig(t *testing.T) *jobRig {
	t.Helper()
	r := &jobRig{storesRig: newStoresRig(t), log: &syncLog{}, dataDir: t.TempDir() + "/data",
		rec: &fakeRecordings{chunks: map[uuid.UUID][]string{}, fail: map[uuid.UUID]error{}}}
	for _, tn := range []dbtest.Tenant{r.a, r.b} {
		_, keyID, err := r.stores.keys.Seal(t.Context(), tn.ID, nil)
		require.NoError(t, err)
		r.exec(t, "UPDATE org_export SET enc_key = $2 WHERE id = $1", tn.Export, keyID)
	}
	r.ofA, r.ofB = r.pending(t, r.a), r.pending(t, r.b)
	r.worker = r.exports(r.stores)
	r.river = r.newClient(t, r.worker)
	r.stateOfB = r.state(t, r.b)
	return r
}

// newClient is the River client of a server with worker, not started. Its purges do
// nothing: newPurgeRig has the real ones.
func (r *jobRig) newClient(t *testing.T, worker *Exports) *river.Client[pgx.Tx] {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(r.log, nil))
	workers := river.NewWorkers()
	river.AddWorker(workers, worker)
	river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[PurgeArgs]) error { return nil }))
	river.AddWorker(workers, river.WorkFunc(func(context.Context, *river.Job[PurgeOwnArgs]) error { return nil }))
	c, err := jobs.NewClient(r.pool, workers, nil, logger, tenancy.Middleware(tenancy.SystemJobs, logger))
	require.NoError(t, err)
	return c
}

// exports is the worker of the server of stores.
func (r *jobRig) exports(stores *Stores) *Exports {
	e := NewExports(r.pool, stores.keys, stores, r.rec, r.dataDir, slog.New(slog.NewTextHandler(r.log, nil)))
	e.pause = time.Millisecond
	return e
}

func (r *jobRig) pending(t *testing.T, tn dbtest.Tenant) ExportArgs {
	t.Helper()
	return ExportArgs{Org: tn.ID, ExportID: one[uuid.UUID](t, r.rig, "INSERT INTO org_export (org_id, requested_by) VALUES ($1, $2) RETURNING id", tn.ID, tn.Owner)}
}

// record adds a finished recording of tn in a store of kind, whose session has
// ended, with these chunks.
func (r *jobRig) record(t *testing.T, tn dbtest.Tenant, kind string, chunks ...string) uuid.UUID {
	t.Helper()
	id := one[uuid.UUID](t, r.rig, `WITH s AS (INSERT INTO session SELECT (jsonb_populate_record(s, jsonb_build_object('id', gen_random_uuid(),
			'ended_at', now(), 'end_reason', 'closed'))).* FROM session s WHERE id = $1 RETURNING id, org_id)
		INSERT INTO recording (session_id, org_id, store, final_hash) SELECT id, org_id, $2, decode(repeat('00', 32), 'hex') FROM s RETURNING session_id`, tn.Session, kind)
	r.rec.mu.Lock()
	defer r.rec.mu.Unlock()
	r.rec.chunks[id] = chunks
	return id
}

// work runs attempt attempt of the export of a in queue.
func (r *jobRig) work(ctx context.Context, e *Exports, a ExportArgs, queue string, attempt int) error {
	return e.Work(rivertest.WorkContext(ctx, r.river), &river.Job[ExportArgs]{JobRow: &rivertype.JobRow{Attempt: attempt, MaxAttempts: 5, Queue: queue}, Args: a})
}

// first runs the first attempt in the queue of the installation.
func (r *jobRig) first(t *testing.T) error {
	t.Helper()
	return r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 1)
}

// columns are status, store, object_key, failure_code, skipped_recordings and
// whether expires_at is a week away.
func (r *jobRig) columns(t testing.TB, a ExportArgs) string {
	t.Helper()
	return one[string](t, r.rig, `SELECT concat_ws(' ', status, coalesce(store, '-'), coalesce(object_key, '-'), coalesce(failure_code, '-'), skipped_recordings,
		coalesce((expires_at BETWEEN now() + interval '167 hours' AND now() + interval '7 days')::text, '-')) FROM org_export WHERE org_id = $1 AND id = $2`, a.Org, a.ExportID)
}

// audited are the audit events about the export of a.
func (r *jobRig) audited(t testing.TB, a ExportArgs) string {
	t.Helper()
	return one[string](t, r.rig, `SELECT coalesce(string_agg(concat_ws(' ', actor_kind, action, target_type, data - 'bytes'), '; ' ORDER BY id), '')
		FROM audit_event WHERE org_id = $1 AND target_id = $2`, a.Org, a.ExportID.String())
}

// state is what the database has of tn that an export of another one must not touch.
func (r *jobRig) state(t testing.TB, tn dbtest.Tenant) string {
	t.Helper()
	var out strings.Builder
	for _, table := range []string{"org_export", "recording", "session", "audit_event", "org_key", "org_storage"} {
		out.WriteString(one[string](t, r.rig, "SELECT coalesce(string_agg(x::text, E'\\n' ORDER BY x::text), '') FROM "+table+" x WHERE org_id = $1", tn.ID))
	}
	return out.String()
}

// requireBUntouched also wants no file left in the directory of the worker.
func (r *jobRig) requireBUntouched(t testing.TB) {
	t.Helper()
	assert.Equal(t, r.stateOfB, r.state(t, r.b))
	for _, name := range r.stored(t) {
		assert.NotContains(t, name, r.b.ID.String())
	}
	entries, err := os.ReadDir(r.dataDir)
	if err == nil {
		assert.Empty(t, entries)
	}
}

// stored are the files in the storage of the installation.
func (r *jobRig) stored(t testing.TB) (out []string) {
	t.Helper()
	require.NoError(t, fs.WalkDir(os.DirFS(r.files), ".", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			out = append(out, path)
		}
		return err
	}))
	return out
}

// open reads the ready export of a as a reader does: from the place and with the
// key that its row names. It returns the stored object too.
func (r *jobRig) open(t *testing.T, a ExportArgs) (m ExportManifest, files map[string]string, stored []byte) {
	t.Helper()
	var kind, key, keyID string
	var size int64
	require.NoError(t, r.sys.QueryRow(t.Context(), "SELECT store, object_key, enc_key, bytes FROM org_export WHERE org_id = $1 AND id = $2 AND status = 'ready'",
		a.Org, a.ExportID).Scan(&kind, &key, &keyID, &size))
	b, err := r.replica(t).Bucket(t.Context(), a.Org, kind, 1)
	require.NoError(t, err)
	rc, err := b.GetObject(t.Context(), key)
	require.NoError(t, err)
	defer rc.Close()
	var object bytes.Buffer
	_, err = object.ReadFrom(rc)
	require.NoError(t, err)
	assert.EqualValues(t, object.Len(), size)
	aead, id, err := r.keys(t, r.box).OpenAEAD(t.Context(), a.Org, orgkey.PurposeExport, a.ExportID)
	require.NoError(t, err)
	assert.Equal(t, id, keyID)
	stored = bytes.Clone(object.Bytes())
	_, files = unpacked(t, openStream(&object, aead, a.ExportID))
	m = verifiedManifest(t, files)
	assert.Equal(t, a.Org, m.OrgID)
	return m, files, stored
}
