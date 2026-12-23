package orglife

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// own gives A its own bucket and returns the kind of it.
func (r *jobRig) own(t *testing.T) string {
	t.Helper()
	r.set(t, r.a, r.fake.settings())
	return r.fake.settings().place()
}

// during runs do once, when the export reads its first recording.
func (r *jobRig) during(do func(context.Context)) {
	r.rec.before = func(ctx context.Context, _ uuid.UUID) {
		r.rec.before = nil
		do(ctx)
	}
}

func (r *jobRig) firstOwn(t *testing.T) error {
	t.Helper()
	return r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExportOwn, 1)
}

// TestExportToOwnBucket: the export of an organization with an own bucket goes
// there and nowhere else, in parts, and nothing unfinished stays.
func TestExportToOwnBucket(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	kind := r.own(t)
	big := string(noise(7, 33<<20)) // over one part
	id, old := r.record(t, r.a, kind, big), r.record(t, r.a, "fs", "before the bucket")
	require.NoError(t, r.firstOwn(t))
	assert.Equal(t, "ready "+kind+" "+place(r.ofA)+" - 0 true", r.columns(t, r.ofA))
	assert.Equal(t, 1, r.fake.Count(r.a.ID.String()+"/exports/"))
	assert.Zero(t, r.fake.Uploads())
	assert.Empty(t, r.stored(t))
	_, files, _ := r.open(t, r.ofA)
	assert.True(t, big == files["recordings/"+id.String()+"/00000000.gz"])
	assert.Equal(t, "before the bucket", files["recordings/"+old.String()+"/00000000.gz"])
	r.requireBUntouched(t)
}

// TestExportUploadFails: an own bucket that refuses the end of the upload keeps
// no part of it, and the owner gets the code of the answer.
func TestExportUploadFails(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	kind := r.own(t)
	r.record(t, r.a, kind, string(noise(7, 33<<20)))
	r.fake.Intercept = func(w http.ResponseWriter, q *http.Request) bool {
		if q.Method != http.MethodPost || !q.URL.Query().Has("uploadId") {
			return false
		}
		w.Header().Set("X-Amz-Request-Id", "1")
		fakes3.Error(w, http.StatusForbidden, "AccessDenied")
		return true
	}
	err := r.firstOwn(t)
	require.Error(t, err)
	assert.NotContains(t, r.log.String(), testSecret)
	assert.Zero(t, r.fake.Uploads())
	require.ErrorAs(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExportOwn, 5), new(*rivertype.JobCancelError))
	assert.Equal(t, "failed - - AccessDenied 0 -", r.columns(t, r.ofA))
	assert.Zero(t, r.fake.Count(""))
	assert.Zero(t, r.fake.Uploads())
	r.requireBUntouched(t)
}

// TestExportEndsMeanwhile: an export whose row went, or that something else ended
// while it ran, leaves no object and does not bring the row back.
func TestExportEndsMeanwhile(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ sql, want string }{
		"deleted": {"DELETE FROM org_export WHERE org_id = $1 AND id = $2", ""},
		"failed":  {"UPDATE org_export SET status = 'failed', failure_code = 'job_lost' WHERE org_id = $1 AND id = $2", "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newJobRig(t)
			r.record(t, r.a, "fs", "x")
			r.during(func(context.Context) { r.exec(t, c.sql, r.ofA.Org, r.ofA.ExportID) })
			require.NoError(t, r.first(t))
			assert.Equal(t, c.want, one[string](t, r.rig, "SELECT coalesce(max(status), '') FROM org_export WHERE org_id = $1 AND id = $2", r.ofA.Org, r.ofA.ExportID))
			assert.Empty(t, r.stored(t))
			assert.Empty(t, r.audited(t, r.ofA))
			require.NoError(t, r.first(t), "nor does another attempt")
			assert.Empty(t, r.stored(t))
			r.requireBUntouched(t)
		})
	}
}

// TestExportOfDeletedRowLeavesNoObject: an attempt after the row went deletes what
// one that was cut off stored.
func TestExportOfDeletedRowLeavesNoObject(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	left := filepath.Join(r.files, "orgs", place(r.ofA))
	require.NoError(t, os.MkdirAll(filepath.Dir(left), 0o700))
	require.NoError(t, os.WriteFile(left, []byte("x"), 0o600))
	r.exec(t, "DELETE FROM org_export WHERE org_id = $1 AND id = $2", r.ofA.Org, r.ofA.ExportID)
	require.NoError(t, r.first(t))
	assert.Empty(t, r.stored(t))
	r.requireBUntouched(t)
}

// TestExportChangesMeanwhile: an export that nobody could read, because its bucket
// or its key is another one now, is not called ready. The next attempt makes one
// that can be read.
func TestExportChangesMeanwhile(t *testing.T) {
	t.Parallel()
	t.Run("bucket replaced", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		kind := r.own(t)
		r.record(t, r.a, "fs", "x")
		other := newOwnFake(t)
		r.during(func(context.Context) { r.set(t, r.a, other.settings()) })
		require.Error(t, r.firstOwn(t))
		assert.Equal(t, "running "+kind+" "+place(r.ofA)+" - 0 -", r.columns(t, r.ofA))
		assert.Zero(t, r.fake.Count(""), "its bucket is still known to the attempt")
		require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExportOwn, 2))
		assert.Equal(t, "ready "+other.settings().place()+" "+place(r.ofA)+" - 0 true", r.columns(t, r.ofA))
		assert.Equal(t, 1, other.Count(""))
		r.requireBUntouched(t)
	})
	t.Run("key replaced", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		r.record(t, r.a, "fs", "x")
		r.during(func(context.Context) {
			r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
			r.worker.keys.Forget(r.a.ID)
			_, _, err := r.worker.keys.Seal(t.Context(), r.a.ID, []byte("a new key"))
			require.NoError(t, err)
		})
		require.Error(t, r.first(t))
		assert.Contains(t, r.columns(t, r.ofA), "running")
		assert.Empty(t, r.stored(t))
		require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 2))
		r.open(t, r.ofA)
		r.requireBUntouched(t)
	})
}

// withoutKey makes A an organization that never had a data key.
func (r *jobRig) withoutKey(t *testing.T) {
	t.Helper()
	r.exec(t, "DELETE FROM org_export WHERE org_id = $1 AND status = 'ready'", r.a.ID)
	r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
	r.worker.keys.Forget(r.a.ID)
}

// TestExportKeepsLostKey: an organization without a data key gets one, unless a
// sealed recording, a sealed secret or an export that is still ready shows that it
// had one: a new key would keep the lost one from coming back.
func TestExportKeepsLostKey(t *testing.T) {
	t.Parallel()
	const export = `INSERT INTO org_export (org_id, status, store, enc_key, object_key, expires_at)
		VALUES ($1, 'ready', 'fs', 'org:00000000', 'x', now() + interval '1 minute')`
	for name, c := range map[string]struct {
		seal, unseal string
		atOnce       bool // the first attempt ends the export
	}{
		"export until its time is over": {export, "UPDATE org_export SET expires_at = now() WHERE org_id = $1 AND status = 'ready'", true},
		"export until it is replaced":   {export, "UPDATE org_export SET status = 'expired', object_key = NULL WHERE org_id = $1 AND status = 'ready'", true},
		"recording": {"UPDATE recording SET enc_version = 1, enc_key = 'org:00000000' WHERE org_id = $1 AND final_hash IS NOT NULL",
			"UPDATE recording SET enc_version = 0, enc_key = NULL WHERE org_id = $1", false},
		"credential after the upgrade": {`INSERT INTO credential (org_id, resource_id, kind, slot, username, ciphertext, key_id)
			SELECT org_id, id, 'password', 'admin', 'root', 'x', 'org:00000000' FROM resource WHERE org_id = $1 LIMIT 1`,
			"UPDATE credential SET key_id = '00000000' WHERE org_id = $1 AND slot = 'admin'", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newJobRig(t)
			keys := func() int { return one[int](t, r.rig, "SELECT count(*) FROM org_key WHERE org_id = $1", r.a.ID) }
			r.withoutKey(t)
			r.record(t, r.a, "fs", "plain")
			require.Positive(t, r.exec(t, c.seal, r.a.ID))
			require.Error(t, r.first(t))
			if !c.atOnce {
				require.Error(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 5))
			}
			assert.Equal(t, "failed - - key_lost 0 -", r.columns(t, r.ofA))
			assert.Zero(t, keys())
			assert.Empty(t, r.stored(t))
			r.requireBUntouched(t)

			r.exec(t, c.unseal, r.a.ID)
			r.ofA = r.pending(t, r.a)
			require.NoError(t, r.first(t), "control")
			r.open(t, r.ofA)
			assert.Equal(t, 1, keys())
			r.requireBUntouched(t)
		})
	}
}

// TestExportUnclearSecrets: while a table does not show whether its secrets have a
// data key, an organization without one gets none.
func TestExportUnclearSecrets(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	r.withoutKey(t)
	owner := dbtest.OwnerPool(t, r.pool)
	_, err := owner.Exec(t.Context(), "CREATE TABLE extra (org_id uuid NOT NULL, x_ciphertext bytea); SELECT werbot_org_rls('extra')")
	require.NoError(t, err)
	require.ErrorContains(t, r.first(t), "no key column for extra.x_ciphertext")
	assert.Zero(t, one[int](t, r.rig, "SELECT count(*) FROM org_key WHERE org_id = $1", r.a.ID))
	assert.Empty(t, r.stored(t))
	_, err = owner.Exec(t.Context(), "DROP TABLE extra")
	require.NoError(t, err)
	require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 2), "control")
	r.requireBUntouched(t)
}

// TestExportRestarts: an attempt that a stop of the server cut off costs nothing;
// the next one deletes what it left, with every version, and gives the same.
func TestExportRestarts(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	kind := r.own(t)
	first, second := r.record(t, r.a, kind, string(noise(7, 33<<20))), r.record(t, r.a, kind, "second")
	for _, at := range []uuid.UUID{first, second} {
		ctx, stop := context.WithCancel(t.Context())
		r.rec.before = func(_ context.Context, id uuid.UUID) {
			if id == at {
				stop()
			}
		}
		err := r.work(ctx, r.worker, r.ofA, jobs.QueueOrgExportOwn, 5)
		require.ErrorIs(t, err, context.Canceled, "so River gives the attempt back")
		assert.NotErrorAs(t, err, new(*rivertype.JobCancelError))
		assert.Contains(t, r.columns(t, r.ofA), "running "+kind)
	}
	r.rec.before = nil
	b, err := r.stores.Bucket(t.Context(), r.a.ID, kind, 1)
	require.NoError(t, err)
	for range 2 { // killed after the upload, twice
		_, err := b.PutObject(t.Context(), place(r.ofA), http.NoBody)
		require.NoError(t, err)
	}
	require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExportOwn, 5))
	assert.Equal(t, 1, r.fake.Count(""))
	m, files, _ := r.open(t, r.ofA)
	assert.True(t, m.Complete)
	assert.Contains(t, files, "recordings/"+first.String()+"/manifest.json")
	assert.Contains(t, files, "recordings/"+second.String()+"/manifest.json")
	r.requireBUntouched(t)
}
