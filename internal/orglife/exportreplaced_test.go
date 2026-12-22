package orglife

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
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
