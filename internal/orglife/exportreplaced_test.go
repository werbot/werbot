package orglife

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/sdk"
)

// TestReplacedExportShown: the owner sees which export replaced one and gets no
// link, and it still counts as the export of the day.
func TestReplacedExportShown(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	h := r.handler(t)
	old, last := r.next(t, 2), r.next(t, 2)
	x, err := get(owner(t, r.a), h, old.ExportID)
	require.NoError(t, err)
	assert.Equal(t, []string{"expired", "", last.ExportID.String()}, []string{x.GetStatus(), x.GetDownloadUrl(), x.GetReplacedBy()})
	x, err = get(owner(t, r.a), h, last.ExportID)
	require.NoError(t, err)
	assert.Equal(t, []string{"ready", "/api/exports/" + last.ExportID.String(), ""}, []string{x.GetStatus(), x.GetDownloadUrl(), x.GetReplacedBy()})

	r.exec(t, "UPDATE org_export SET created_at = now() - interval '25 hours' WHERE id = $1", last.ExportID)
	_, err = start(owner(t, r.a), h)
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	r.exec(t, "UPDATE org_export SET created_at = now() - interval '25 hours' WHERE id = $1", old.ExportID)
	_, err = start(owner(t, r.a), h)
	require.NoError(t, err, "control")
}

// TestReplacedExportDeleted: the export that replaces another one queues the
// deletion of its object, in an own bucket too. A purge that runs already takes the
// place of that job; the next one finds the row.
func TestReplacedExportDeleted(t *testing.T) {
	t.Parallel()
	t.Run("installation", func(t *testing.T) {
		t.Parallel()
		r := newReplaceRig(t)
		old := r.next(t, 0)
		assert.Zero(t, r.queued(t, "orglife.purge"))
		r.next(t, 0)
		assert.Equal(t, 1, r.queued(t, "orglife.purge"))
		assert.Zero(t, r.queued(t, "orglife.purge_own"))
		r.next(t, 0)
		assert.Equal(t, 1, r.queued(t, "orglife.purge"), "jobs do not pile up")
		assert.Equal(t, "expired object", r.row(t, old))
		r.purge(t)
		assert.Equal(t, "expired", r.row(t, old))
		assert.Len(t, r.stored(t), 1)
	})
	t.Run("a purge runs", func(t *testing.T) {
		t.Parallel()
		r := newReplaceRig(t)
		old := r.next(t, 0)
		_, err := r.river.Insert(t.Context(), PurgeArgs{}, nil)
		require.NoError(t, err)
		r.exec(t, "UPDATE river_job SET state = 'running', attempt = 1, attempted_at = now() WHERE kind = 'orglife.purge'")
		r.next(t, 0)
		assert.Equal(t, 1, r.queued(t, "orglife.purge"))
		r.exec(t, "UPDATE river_job SET state = 'completed', finalized_at = now() WHERE kind = 'orglife.purge'")
		assert.Equal(t, "expired object", r.row(t, old))
		r.purge(t) // of the next hour
		assert.Equal(t, "expired", r.row(t, old))
	})
	t.Run("own bucket with a lock", func(t *testing.T) {
		t.Parallel()
		r := newReplaceRig(t)
		r.own(t)
		r.queue = jobs.QueueOrgExportOwn
		old := r.next(t, 0)
		r.lock(t, old, time.Now().Add(time.Hour))
		last := r.next(t, 0)
		assert.Equal(t, 1, r.ownJobs(t, r.a))
		assert.Zero(t, r.queued(t, "orglife.purge"))
		r.purgeOwn(t, r.a)
		assert.Equal(t, "expired object", r.row(t, old))
		assert.Equal(t, 1, r.logged(logStays))
		r.lock(t, old, time.Time{})
		r.purgeOwn(t, r.a)
		assert.Equal(t, "expired", r.row(t, old))
		assert.Zero(t, r.fake.Count(exportPrefix(old)))
		assert.Equal(t, 1, r.fake.Count(exportPrefix(last)))
	})
}

// TestExportKeepsReadable: the most complete export keeps its place while it can
// still be opened, wherever the new ones go. It loses it only when the own bucket
// that has it was replaced or removed, or when its key was. What is not clear loses
// nothing. Never more than two are ready.
func TestExportKeepsReadable(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		own    bool // the exports before the change go to an own bucket
		change func(*testing.T, *replaceRig)
		queue  string // after the change
		stays  bool
		opens  bool // the owner can download it after the change
	}{
		"first own bucket": {false, func(t *testing.T, r *replaceRig) { r.own(t) }, jobs.QueueOrgExportOwn, true, true},
		"plan ends":        {true, planEnds, jobs.QueueOrgExportOwn, true, true},
		"plan ends, secret of the bucket does not open": {true, func(t *testing.T, r *replaceRig) {
			planEnds(t, r)
			r.exec(t, "UPDATE org_storage SET secret_ciphertext = 'x', updated_at = now() WHERE org_id = $1", r.a.ID)
			_, err := r.stores.Bucket(t.Context(), r.a.ID, r.fake.settings().place(), 1)
			require.Error(t, err)
			require.NotErrorIs(t, err, apperr.ErrUnavailable, "control: it does not say that the bucket is gone")
		}, jobs.QueueOrgExportOwn, true, false},
		"storage of the installation changed": {false, func(t *testing.T, r *replaceRig) {
			r.stores.installKind = "s3"
			r.exec(t, "UPDATE recording SET store = 's3' WHERE org_id = $1", r.a.ID) // else none can be read
		}, jobs.QueueOrgExport, true, false},
		"own bucket replaced": {true, func(t *testing.T, r *replaceRig) { r.set(t, r.a, newOwnFake(t).settings()) }, jobs.QueueOrgExportOwn, false, false},
		"own bucket removed": {true, func(t *testing.T, r *replaceRig) {
			_, err := r.storage.Delete(owner(t, r.a))
			require.NoError(t, err)
		}, jobs.QueueOrgExport, false, false},
		"key replaced": {false, func(t *testing.T, r *replaceRig) {
			r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
			r.worker.keys.Forget(r.a.ID)
			_, _, err := r.worker.keys.Seal(t.Context(), r.a.ID, []byte("a new key"))
			require.NoError(t, err)
		}, jobs.QueueOrgExport, false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReplaceRig(t)
			if c.own {
				r.own(t)
				r.queue = jobs.QueueOrgExportOwn
			}
			best, some := r.next(t, 0), r.next(t, 2)
			assert.Equal(t, []uuid.UUID{best.ExportID, some.ExportID}, r.ready(t), "control")
			c.change(t, r)
			r.queue = c.queue
			after := r.next(t, 5)
			assert.Equal(t, after.ExportID.String(), r.replacedBy(t, some), "less complete than the first one, or gone with it")
			kept := best
			if !c.stays {
				kept = after
				assert.Equal(t, after.ExportID.String(), r.replacedBy(t, best))
				assert.Equal(t, []uuid.UUID{after.ExportID}, r.ready(t))
			}
			last := r.next(t, 7)
			assert.Equal(t, []uuid.UUID{kept.ExportID, last.ExportID}, r.ready(t))
			if c.opens {
				r.ofA = best
				newDownloadRig(t, r.jobRig).whole(t)
			}
			r.requireBUntouched(t)
		})
	}
}

// planEnds sends new recordings and exports of A to the installation; the settings
// of its bucket stay.
func planEnds(_ *testing.T, r *replaceRig) {
	r.allow = func(context.Context, uuid.UUID) error { return sdk.ErrLimitReached }
}

// TestExportBucketGoesAtTheEnd: when the own bucket is removed or replaced after the
// last look at it and before the export is ready, the export does not become ready
// where nobody could open it. The older ones stay as they are, nothing of it stays in
// the bucket that went, and the next attempt makes it in the storage of now.
func TestExportBucketGoesAtTheEnd(t *testing.T) {
	t.Parallel()
	remove := func(t *testing.T, r *replaceRig) string {
		_, err := r.storage.Delete(owner(t, r.a))
		require.NoError(t, err)
		return "fs"
	}
	replace := func(t *testing.T, r *replaceRig) string {
		next := newOwnFake(t).settings()
		r.set(t, r.a, next)
		return next.place()
	}
	for name, c := range map[string]struct {
		attempt int
		change  func(*testing.T, *replaceRig) (kind string) // of the storage of now
		queue   string                                      // of the next attempt
	}{
		"removed":               {1, remove, jobs.QueueOrgExport},
		"replaced":              {1, replace, jobs.QueueOrgExportOwn},
		"removed, last attempt": {5, remove, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReplaceRig(t)
			older := []uuid.UUID{r.next(t, 1).ExportID, r.next(t, 2).ExportID}
			state := func() string {
				return one[string](t, r.rig, "SELECT string_agg(e::text, ';' ORDER BY id) FROM org_export e WHERE org_id = $1 AND id = ANY($2)", r.a.ID, older)
			}
			before := state()
			went := r.own(t)
			r.damage(0)
			a := r.pending(t, r.a)

			tx, err := r.sys.Begin(t.Context()) // holds finish at its first statement
			require.NoError(t, err)
			defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
			_, err = tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR NO KEY UPDATE", r.a.ID)
			require.NoError(t, err)
			ended := make(chan error, 1)
			go func() { ended <- r.work(t.Context(), r.worker, a, jobs.QueueOrgExportOwn, c.attempt) }()
			r.waiting(t, 1)
			assert.Equal(t, 1, r.fake.Count(exportPrefix(a)), "control: the archive is in the bucket")
			kind := c.change(t, r)
			require.NoError(t, tx.Commit(t.Context()))
			err = <-ended

			require.Error(t, err)
			assert.Equal(t, older, r.ready(t))
			assert.Equal(t, before, state())
			assert.Zero(t, r.fake.Count(exportPrefix(a)), "nothing stays in the bucket that went")
			assert.Zero(t, r.queued(t, "orglife.purge")+r.ownJobs(t, r.a))
			if c.queue == "" {
				require.ErrorAs(t, err, new(*rivertype.JobCancelError))
				assert.Equal(t, "failed - - failed 0 -", r.columns(t, a))
				assert.Equal(t, `system org_export.failed org_export {"code": "failed"}`, r.audited(t, a))
				return
			}
			require.NotErrorAs(t, err, new(*rivertype.JobCancelError), "tried again")
			assert.Equal(t, "running "+went+" "+place(a)+" - 0 -", r.columns(t, a))
			assert.Empty(t, r.audited(t, a))
			require.NoError(t, r.work(t.Context(), r.worker, a, c.queue, 2))
			assert.Equal(t, "ready "+kind+" "+place(a)+" - 0 true", r.columns(t, a))
			r.open(t, a)
			assert.Equal(t, []uuid.UUID{a.ExportID}, r.ready(t))
			r.requireBUntouched(t)
		})
	}
}
