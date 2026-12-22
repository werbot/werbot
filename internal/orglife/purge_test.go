package orglife

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
)

// TestPurgeExpiresExports: an export whose time is over is expired and its object
// goes, as does what a failed one left. Exports with time left keep both, of A and
// of B, and nothing else of A goes.
func TestPurgeExpiresExports(t *testing.T) {
	r := newPurgeRig(t)
	old, failed := r.made(t, r.a, "fs", "ready", "-1 second"), r.made(t, r.a, "fs", "failed", "5 days")
	r.job(t, failed, jobs.QueueOrgExport, "cancelled", "1 minute") // it gave up itself
	expired := r.made(t, r.a, "fs", "expired", "-3 days")          // what an earlier purge did not delete
	fresh, ofB := r.made(t, r.a, "fs", "ready", "1 hour"), r.made(t, r.b, "fs", "ready", "1 hour")
	b, err := r.stores.Bucket(t.Context(), r.a.ID, "fs", 1)
	require.NoError(t, err)
	_, err = b.Put(t.Context(), r.a.ID, r.a.Session, 0, []byte("a recording"))
	require.NoError(t, err)
	r.stateOfB = r.state(t, r.b)
	require.Len(t, r.stored(t), 6, "control")

	for range 2 { // the second time there is nothing to do
		r.purge(t)
		assert.Equal(t, "expired", r.row(t, old))
		assert.Equal(t, "failed AccessDenied", r.row(t, failed))
		assert.Equal(t, "expired", r.row(t, expired))
		assert.Equal(t, "ready object", r.row(t, fresh))
		assert.ElementsMatch(t, []string{"orgs/" + place(fresh), "orgs/" + place(ofB), "orgs/" + r.a.ID.String() + "/" + r.a.Session.String() + "/00000000.gz"}, r.stored(t))
		assert.Equal(t, "pending", r.row(t, r.ofA), "its job waits")
		assert.Equal(t, r.stateOfB, r.state(t, r.b))
		assert.Empty(t, r.log.String())
	}
	assert.Zero(t, r.ownJobs(t, r.a)+r.ownJobs(t, r.b))
}

// TestPurgeOneOrganizationFails: an organization whose object cannot be deleted
// keeps it for the next hour, its export is expired all the same, and the others
// get their turn. The log has one line about all that stays.
func TestPurgeOneOrganizationFails(t *testing.T) {
	r := newPurgeRig(t)
	first, second := r.made(t, r.a, "fs", "ready", "-1 second"), r.made(t, r.a, "fs", "ready", "-1 second")
	ofB := r.made(t, r.b, "fs", "ready", "-1 second")
	r.exec(t, "DELETE FROM org_export WHERE status = 'pending'")
	r.stores.install = failingStore{installBucket: r.install, org: r.a.ID.String()}
	r.purge(t)
	assert.Equal(t, "expired object", r.row(t, first))
	assert.Equal(t, "expired object", r.row(t, second))
	assert.Equal(t, "expired", r.row(t, ofB))
	assert.Len(t, r.stored(t), 2)
	assert.Equal(t, 1, r.logged(logStays))
	assert.Contains(t, r.log.String(), "exports=2")

	r.stores.install = r.install
	r.purge(t)
	assert.Equal(t, "expired", r.row(t, first))
	assert.Empty(t, r.stored(t))
	assert.Equal(t, 1, r.logged(logStays))
}

// TestPurgeStorageDoesNotAnswer: a storage of the installation that hangs uses up
// the time of the purge, but no export stays ready because of it. The time ends
// here when the storage is asked first.
func TestPurgeStorageDoesNotAnswer(t *testing.T) {
	r := newPurgeRig(t)
	ofA, ofB := r.made(t, r.a, "fs", "ready", "-1 second"), r.made(t, r.b, "fs", "ready", "-1 second")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.stores.install = failingStore{installBucket: r.install, over: cancel}
	require.ErrorIs(t, r.exports.purge(rivertest.WorkContext(ctx, r.client)), context.Canceled)
	assert.Equal(t, "expired object", r.row(t, ofA))
	assert.Equal(t, "expired object", r.row(t, ofB))
	assert.Contains(t, r.log.String(), "exports=2")
}

// TestPurgeStorageOfInstallationChanged: exports in a storage that the installation
// does not use now keep their place, with one line in the log for a run. Nothing
// is deleted in the present one. When the setting comes back they go.
func TestPurgeStorageOfInstallationChanged(t *testing.T) {
	r := newPurgeRig(t)
	a, ofB := r.made(t, r.a, "fs", "ready", "-1 second"), r.made(t, r.b, "fs", "ready", "-1 second")
	r.stores.installKind = "s3"
	for run := 1; run <= 2; run++ {
		r.purge(t)
		assert.Equal(t, "expired object", r.row(t, a))
		assert.Equal(t, "expired object", r.row(t, ofB))
		assert.Len(t, r.stored(t), 2)
		assert.Equal(t, run, r.logged(logStays))
	}
	assert.Zero(t, r.logged(logRemoved))
	assert.Contains(t, r.log.String(), "exports=2")

	r.stores.installKind = "fs"
	r.purge(t)
	assert.Equal(t, "expired", r.row(t, a))
	assert.Equal(t, "expired", r.row(t, ofB))
	assert.Empty(t, r.stored(t))
	assert.Equal(t, 2, r.logged(logStays))
}

// TestPurgeTwoServers: two servers that purge at once do the same work once.
func TestPurgeTwoServers(t *testing.T) {
	r := newPurgeRig(t)
	r.own(t)
	kind := r.fake.settings().place()
	var lost, over []ExportArgs
	for range 5 {
		lost = append(lost, r.pending(t, r.a), r.pending(t, r.b))
		over = append(over, r.made(t, r.a, "fs", "ready", "-1 second"), r.made(t, r.b, "fs", "ready", "-1 second"))
	}
	r.made(t, r.a, kind, "ready", "-1 second")
	var servers sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		stores := r.replica(t)
		client := r.purgeServer(t, stores)
		servers.Go(func() { errs[i] = r.old(stores).purge(rivertest.WorkContext(t.Context(), client)) })
	}
	servers.Wait()
	require.NoError(t, errors.Join(errs...))
	for _, a := range lost {
		assert.Equal(t, "failed interrupted", r.row(t, a))
		assert.Equal(t, `system org_export.failed org_export {"code": "interrupted"}`, r.audited(t, a))
	}
	for _, a := range over {
		assert.Equal(t, "expired", r.row(t, a))
	}
	assert.Empty(t, r.stored(t))
	assert.Equal(t, 1, r.ownJobs(t, r.a))
}

// TestPurgeJobArgs: a purge runs in maintenance and the deletion in own buckets
// does not; neither waits for a retry of its own, and each ends before River takes
// it for stuck.
func TestPurgeJobArgs(t *testing.T) {
	assert.Equal(t, jobs.QueueMaintenance, PurgeArgs{}.InsertOpts().Queue)
	assert.Equal(t, jobs.QueueOrgExportOwn, PurgeOwnArgs{}.InsertOpts().Queue)
	for _, args := range []river.JobArgsWithInsertOpts{PurgeArgs{}, PurgeOwnArgs{}} {
		assert.Equal(t, 1, args.InsertOpts().MaxAttempts)
	}
	assert.Less(t, (*purgeWorker)(nil).Timeout(nil), jobs.RescueStuckJobsAfter)
	assert.Less(t, (*purgeOwnWorker)(nil).Timeout(nil), jobs.RescueStuckJobsAfter)
}
