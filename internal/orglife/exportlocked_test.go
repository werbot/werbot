package orglife

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/sdk"
)

// cutOff leaves the export of A as an attempt that was killed after its upload to
// the storage kind does.
func (r *purgeRig) cutOff(t *testing.T, kind string) {
	t.Helper()
	r.exec(t, "UPDATE org_export SET status = 'running', store = $3, enc_key = 'org:00000000', object_key = $4 WHERE org_id = $1 AND id = $2",
		r.ofA.Org, r.ofA.ExportID, kind, place(r.ofA))
	b, err := r.stores.Bucket(t.Context(), r.a.ID, kind, 1)
	require.NoError(t, err)
	_, err = b.PutObject(t.Context(), exportKey(r.ofA), strings.NewReader("cut off"))
	require.NoError(t, err)
}

// requireGivenUp runs the last attempt in queue, which must fail, and wants the
// place of what was left in kind in the row.
func (r *purgeRig) requireGivenUp(t *testing.T, queue, kind string) {
	t.Helper()
	require.ErrorAs(t, r.work(t.Context(), r.worker, r.ofA, queue, 5), new(*rivertype.JobCancelError))
	assert.Equal(t, "failed "+kind+" "+place(r.ofA)+" failed 0 -", r.columns(t, r.ofA))
}

// TestExportGivesUpWithLockedObject: when a lock keeps what an attempt stored, the
// failed export keeps its place, and a purge deletes it once the lock is over.
func TestExportGivesUpWithLockedObject(t *testing.T) {
	r := newPurgeRig(t)
	kind := r.own(t)
	r.cutOff(t, kind)
	r.lock(t, r.ofA, time.Now().Add(time.Hour))
	r.rec.fail[r.record(t, r.a, kind, "x")] = errors.New("broken")
	r.requireGivenUp(t, jobs.QueueOrgExportOwn, kind)

	r.purge(t)
	assert.Equal(t, 1, r.ownJobs(t, r.a))
	r.purgeOwn(t, r.a)
	assert.Equal(t, "failed failed object", r.row(t, r.ofA))
	assert.Equal(t, 1, r.fake.Count(""))
	r.lock(t, r.ofA, time.Time{})
	r.purgeOwn(t, r.a)
	assert.Equal(t, "failed failed", r.row(t, r.ofA))
	assert.Zero(t, r.fake.Count(""))
}

// TestExportBesideLockedObject: a version that a lock keeps does not stop the next
// attempt. Its export is a newer version at the same place and is the one that is
// read; both go when the time of the export is over.
func TestExportBesideLockedObject(t *testing.T) {
	r := newPurgeRig(t)
	kind := r.own(t)
	r.cutOff(t, kind)
	old := r.fake.Find(place(r.ofA), "")
	old.Until, old.Mode = time.Now().Add(time.Hour), "GOVERNANCE"
	require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExportOwn, 2))
	assert.Equal(t, "ready "+kind+" "+place(r.ofA)+" - 0 true", r.columns(t, r.ofA))
	r.open(t, r.ofA)
	assert.Equal(t, 2, r.fake.Count(""))

	r.exec(t, "UPDATE org_export SET expires_at = now() WHERE id = $1", r.ofA.ExportID)
	r.purge(t)
	r.purgeOwn(t, r.a)
	assert.Equal(t, "expired object", r.row(t, r.ofA))
	assert.Equal(t, 1, r.fake.Count(""), "the locked version")
	old.Until = time.Time{}
	r.purgeOwn(t, r.a)
	assert.Equal(t, "expired", r.row(t, r.ofA))
	assert.Zero(t, r.fake.Count(""))
}

// TestExportKeepsPlaceInOtherStorage: a row names one place. While something is
// left in another storage than the one for new exports, no attempt stores anything
// there, and the failed export still names the place of what is left.
func TestExportKeepsPlaceInOtherStorage(t *testing.T) {
	t.Run("locked in the own bucket", func(t *testing.T) {
		r := newPurgeRig(t)
		kind := r.own(t)
		r.cutOff(t, kind)
		r.lock(t, r.ofA, time.Now().Add(time.Hour))
		r.allow = func(context.Context, uuid.UUID) error { return sdk.ErrLimitReached }
		require.Error(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExportOwn, 1))
		assert.Contains(t, r.columns(t, r.ofA), "running "+kind)
		r.requireGivenUp(t, jobs.QueueOrgExportOwn, kind)
		assert.Empty(t, r.stored(t))
		assert.Equal(t, 1, r.fake.Count(""))
		r.lock(t, r.ofA, time.Time{})
		r.purgeOwn(t, r.a)
		assert.Equal(t, "failed failed", r.row(t, r.ofA))
		assert.Zero(t, r.fake.Count(""))
	})
	t.Run("former storage of the installation", func(t *testing.T) {
		r := newPurgeRig(t)
		r.cutOff(t, "fs")
		r.stores.installKind = "s3"
		r.requireGivenUp(t, jobs.QueueOrgExport, "fs")
		assert.Equal(t, []string{"orgs/" + place(r.ofA)}, r.stored(t))
		r.stores.installKind = "fs"
		r.purge(t)
		assert.Equal(t, "failed failed", r.row(t, r.ofA))
		assert.Empty(t, r.stored(t))
	})
}

// TestExportForgetsRemovedBucket: what an attempt left in an own bucket that is
// not set any more stays there, and the next attempt goes on.
func TestExportForgetsRemovedBucket(t *testing.T) {
	r := newPurgeRig(t)
	r.cutOff(t, r.own(t))
	_, err := r.storage.Delete(owner(t, r.a))
	require.NoError(t, err)
	require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 2))
	assert.Equal(t, "ready fs "+place(r.ofA)+" - 0 true", r.columns(t, r.ofA))
	assert.Equal(t, 1, r.fake.Count(""))
}
