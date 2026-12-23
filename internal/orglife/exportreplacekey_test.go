package orglife

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// newKey gives A another data key and returns the wrapped one that it had.
func (r *replaceRig) newKey(t *testing.T) (lost []byte) {
	t.Helper()
	lost = one[[]byte](t, r.rig, "SELECT wrapped FROM org_key WHERE org_id = $1", r.a.ID)
	r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
	r.worker.keys.Forget(r.a.ID)
	_, _, err := r.worker.keys.Seal(t.Context(), r.a.ID, []byte("a new key"))
	require.NoError(t, err)
	return lost
}

// whole is all there is of the export a: its row, its audit events, its object.
func (r *replaceRig) whole(t *testing.T, a ExportArgs) string {
	t.Helper()
	row := one[string](t, r.rig, "SELECT e::text FROM org_export e WHERE org_id = $1 AND id = $2", a.Org, a.ExportID)
	var object []byte
	if strings.HasPrefix(one[string](t, r.rig, "SELECT store FROM org_export WHERE id = $1", a.ExportID), kindOwn) {
		v := r.fake.Find(place(a), "")
		require.NotNil(t, v)
		object = v.Body
	} else {
		var err error
		object, err = os.ReadFile(filepath.Join(r.files, "orgs", place(a)))
		require.NoError(t, err)
	}
	require.NotEmpty(t, object)
	return row + "\n" + r.audited(t, a) + "\n" + string(object)
}

// ofKey is what one data key makes.
type ofKey struct {
	skipped []int // of its exports, in this order
	stay    []int // which of them stay ready
}

// keptExport is a ready export of an earlier key, as it was before the key changed.
type keptExport struct {
	ExportArgs
	before string
}

func (r *replaceRig) requireWhole(t *testing.T, old []keptExport) {
	t.Helper()
	for _, a := range old {
		require.True(t, a.before == r.whole(t, a.ExportArgs), "an export of an earlier key changed")
	}
}

// purgeAll runs both purges.
func (r *replaceRig) purgeAll(t *testing.T) {
	t.Helper()
	r.purge(t)
	r.purgeOwn(t, r.a)
}

// makeWith makes the exports of k with the present key and returns those that stay
// ready. Nothing of old changes, and no purge is queued before one of the same key
// is replaced.
func (r *replaceRig) makeWith(t *testing.T, k ofKey, old []keptExport) (present []ExportArgs) {
	t.Helper()
	r.exec(t, "DELETE FROM river_job WHERE kind LIKE 'orglife.purge%'")
	purges := func() int { return r.queued(t, "orglife.purge") + r.ownJobs(t, r.a) }
	made := []ExportArgs{r.next(t, k.skipped[0])}
	r.requireWhole(t, old)
	assert.Zero(t, purges(), "nothing to delete")
	for _, skipped := range k.skipped[1:] {
		made = append(made, r.next(t, skipped))
		r.requireWhole(t, old)
	}
	assert.Equal(t, len(k.stay) < len(k.skipped), purges() > 0, "control: one of the same key is replaced")
	r.purgeAll(t)
	r.requireWhole(t, old)
	for _, n := range k.stay {
		present = append(present, made[n])
	}
	return present
}

// TestExportKeepsOtherKey: an export that is sealed with another key than the new
// one is never replaced, since that key can come back: its row, its audit events and
// its object stay as they are and no purge is queued for it, whatever else changed.
// It goes when its own time is over. Of each key two are ready at most.
func TestExportKeepsOtherKey(t *testing.T) {
	t.Parallel()
	same := func(*testing.T, *replaceRig) {}
	enterAgain := func(t *testing.T, r *replaceRig) { r.own(t) }
	remove := func(t *testing.T, r *replaceRig) {
		_, err := r.storage.Delete(owner(t, r.a))
		require.NoError(t, err)
		r.queue = jobs.QueueOrgExport
	}
	for name, c := range map[string]struct {
		queue   string                        // of the exports of the first key
		change  func(*testing.T, *replaceRig) // what else changes with the key
		removed bool                          // the bucket of the first ones, which then keeps their objects
		keys    []ofKey
	}{
		"one ready": {jobs.QueueOrgExport, same, false, []ofKey{{[]int{0}, []int{0}}, {[]int{0, 0}, []int{1}}}},
		"two ready": {jobs.QueueOrgExport, same, false, []ofKey{{[]int{0, 2}, []int{0, 1}}, {[]int{5, 7, 0}, []int{2}}}},
		"the older ones are less complete": {jobs.QueueOrgExport, same, false,
			[]ofKey{{[]int{4, 6}, []int{0, 1}}, {[]int{0, 3}, []int{0, 1}}}},
		"two changes of the key": {jobs.QueueOrgExport, same, false,
			[]ofKey{{[]int{0, 2}, []int{0, 1}}, {[]int{3, 1, 4}, []int{1, 2}}, {[]int{0, 0, 9}, []int{1, 2}}}},
		"own bucket, secret entered again": {jobs.QueueOrgExportOwn, enterAgain, false,
			[]ofKey{{[]int{0, 2}, []int{0, 1}}, {[]int{0, 0}, []int{1}}}},
		"own bucket removed too": {jobs.QueueOrgExportOwn, remove, true,
			[]ofKey{{[]int{0, 2}, []int{0, 1}}, {[]int{0, 0}, []int{1}}}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReplaceRig(t)
			if r.queue = c.queue; c.queue == jobs.QueueOrgExportOwn {
				r.own(t)
			}
			present := r.makeWith(t, c.keys[0], nil)
			var old []keptExport
			for _, k := range c.keys[1:] {
				for _, a := range present {
					old = append(old, keptExport{a, r.whole(t, a)})
				}
				ready := r.ready(t)
				r.newKey(t)
				c.change(t, r)
				present = r.makeWith(t, k, old)
				assert.Equal(t, append(ready, ids(present)...), r.ready(t))
			}

			for _, a := range old {
				r.exec(t, "UPDATE org_export SET expires_at = now() - interval '1 second' WHERE org_id = $1 AND id = $2", a.Org, a.ExportID)
			}
			r.purgeAll(t)
			for _, a := range old {
				assert.Equal(t, "expired", r.row(t, a.ExportArgs))
				assert.Empty(t, r.replacedBy(t, a.ExportArgs))
				assert.Equal(t, c.removed, r.fake.Count(exportPrefix(a.ExportArgs)) > 0)
				assert.NotContains(t, r.stored(t), "orgs/"+place(a.ExportArgs))
			}
			assert.Equal(t, ids(present), r.ready(t))
			for _, a := range present {
				r.open(t, a)
			}
			r.requireBUntouched(t)
		})
	}
}

func ids(exports []ExportArgs) (out []uuid.UUID) {
	for _, a := range exports {
		out = append(out, a.ExportID)
	}
	return out
}

// TestExportOpensWithRestoredKey: exports made before the key was lost cannot be
// downloaded while another one is there, and can when the lost one is back, also
// after a new export became ready. The next one then replaces those of its key only.
func TestExportOpensWithRestoredKey(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	best, some := r.next(t, 0), r.next(t, 2)
	d := newDownloadRig(t, r.jobRig)
	d.ofA = best
	d.whole(t)
	lost := r.newKey(t)
	between := r.next(t, 0)
	d.failed(t, http.StatusInternalServerError, "the data key of this export is lost\n")

	r.exec(t, "UPDATE org_key SET wrapped = $2 WHERE org_id = $1", r.a.ID, lost)
	r.worker.keys.Forget(r.a.ID)
	for _, a := range []ExportArgs{best, some} {
		d.ofA = a
		d.whole(t)
	}
	last := r.next(t, 0)
	assert.Equal(t, ids([]ExportArgs{between, last}), r.ready(t))
	assert.Equal(t, last.ExportID.String(), r.replacedBy(t, best))
	assert.Equal(t, last.ExportID.String(), r.replacedBy(t, some))
	r.requireBUntouched(t)
}

// TestExportWaitsForLostKey: while the only things sealed with a lost key are ready
// exports, the next export makes no new key: it fails, they stay as they are, and
// with the row of the key back they can be downloaded and a new export works.
func TestExportWaitsForLostKey(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	r.ofA = r.next(t, 0)
	before := r.whole(t, r.ofA)
	row := one[string](t, r.rig, "SELECT to_jsonb(k)::text FROM org_key k WHERE org_id = $1", r.a.ID)
	r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
	r.worker.keys.Forget(r.a.ID)

	a := r.pending(t, r.a)
	for _, attempt := range []int{1, 5} {
		require.ErrorIs(t, r.work(t.Context(), r.worker, a, r.queue, attempt), orgkey.ErrNoKey)
	}
	assert.Equal(t, "failed key_lost", r.row(t, a))
	assert.Zero(t, one[int](t, r.rig, "SELECT count(*) FROM org_key WHERE org_id = $1", r.a.ID))
	require.True(t, before == r.whole(t, r.ofA), "the ready export changed")

	r.exec(t, "INSERT INTO org_key SELECT * FROM jsonb_populate_record(NULL::org_key, $1::jsonb)", row)
	newDownloadRig(t, r.jobRig).whole(t)
	assert.Equal(t, r.next(t, 0).ExportID.String(), r.replacedBy(t, r.ofA))
	r.requireBUntouched(t)
}
