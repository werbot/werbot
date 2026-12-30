package orglife

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPurgeReportAtTheBegin: the report names every storage where the organization has
// objects before anything goes, with what the rows say about it, and the one in use with
// its place. An export without an object is nowhere. The next run finds the storage that
// the rows only name by its kind, and the counts stay with it.
func TestPurgeReportAtTheBegin(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	const own = "org:0123456789abcdef0123456789abcdef"
	r.exec(t, "UPDATE recording SET store = $2 WHERE org_id = $1", r.a.ID, own)
	r.exec(t, "UPDATE org_export SET store = 'fs' WHERE org_id = $1", r.a.ID)
	r.exec(t, "INSERT INTO org_export (org_id, status, failure_code, store) VALUES ($1, 'failed', 'interrupted', 'fs')", r.a.ID)
	r.exec(t, `WITH s AS (INSERT INTO session (org_id, client_ip, end_reason, ended_at) VALUES ($1, '127.0.0.1', 'closed', now()) RETURNING id, org_id)
		INSERT INTO recording (session_id, org_id, store) SELECT id, org_id, 's3' FROM s`, r.a.ID)
	begin := func() purgeReport {
		t.Helper()
		run := &purgeRun{Purger: r.purger, org: r.a.ID}
		require.NoError(t, run.begin(t.Context()))
		stored, err := decodeReport(one[[]byte](t, r.rig, "SELECT purge_report FROM organization WHERE id = $1", r.a.ID))
		require.NoError(t, err)
		return stored
	}
	s3, all := s3Place(r.fake), installPrefixes(r.a.ID)
	want := purgeReport{InUse: s3, Stores: map[string]purgeRemains{own: {Recordings: 1}, "fs": {Prefixes: all, Exports: 1}, s3: {Prefixes: all, Recordings: 1}}}
	assert.Equal(t, want, begin())
	r.exec(t, "DELETE FROM org_export WHERE org_id = $1", r.a.ID)
	since := one[string](t, r.rig, "SELECT purge_started_at::text FROM organization WHERE id = $1", r.a.ID)
	assert.Equal(t, want, begin(), "what a run did does not change it")
	assert.Equal(t, since, one[string](t, r.rig, "SELECT purge_started_at::text FROM organization WHERE id = $1", r.a.ID))

	dir := t.TempDir()
	r.moves(t, dir)
	want.InUse = "fs:" + dir
	want.Stores["fs:"+dir] = want.Stores["fs"]
	delete(want.Stores, "fs")
	assert.Equal(t, want, begin())
	other := t.TempDir()
	r.moves(t, other)
	want.InUse, want.Stores["fs:"+other] = "fs:"+other, purgeRemains{Prefixes: all}
	assert.Equal(t, want, begin(), "no row says anything about this one")

	want.Stores = map[string]purgeRemains{"a": {Locked: 1}, "b": {Locked: 2}}
	assert.Equal(t, 3, want.locked())
}

// TestPurgeReportHasOtherWriters: a run saves what it did, not what it read of the storages, of
// the events and of what an operator gave up meanwhile.
func TestPurgeReportHasOtherWriters(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.exec(t, `UPDATE organization SET purge_started_at = now(), purge_report = '{"rows": 1, "in_use": "s3", "stores": {"s3": {}}, "told": {"storage": "2026-01-01T00:00:00Z"},
		"left": {"fs": {"by": "00000000-0000-0000-0000-000000000000", "at": "2026-01-01T00:00:00Z"}}}' WHERE id = $1`, r.a.ID)
	run := &purgeRun{Purger: r.purger, org: r.a.ID, report: purgeReport{Rows: 7, InUse: "x", Stores: map[string]purgeRemains{"x": {}},
		Told: map[string]time.Time{"error": time.Now()}, Left: map[string]leftBy{"s3": {By: uuid.New()}}}}
	require.NoError(t, run.save(t.Context()))
	assert.Equal(t, "7 s3 s3 storage fs", one[string](t, r.rig, `SELECT concat_ws(' ', purge_report->>'rows', purge_report->>'in_use',
		(SELECT string_agg(k, ' ') FROM jsonb_object_keys(purge_report->'stores') k), (SELECT string_agg(k, ' ') FROM jsonb_object_keys(purge_report->'told') k),
		(SELECT string_agg(k, ' ') FROM jsonb_object_keys(purge_report->'left') k)) FROM organization WHERE id = $1`, r.a.ID))
}
