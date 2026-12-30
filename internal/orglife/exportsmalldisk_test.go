package orglife

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/recstore"
)

// smallDisk is the directory of WERBOT_TEST_SMALL_DIR and what is free there.
func smallDisk(t *testing.T) (dir string, free func() int) {
	t.Helper()
	dir = os.Getenv("WERBOT_TEST_SMALL_DIR")
	if dir == "" {
		t.Skip("WERBOT_TEST_SMALL_DIR is not set: a directory on a file system of 4 to 64 MiB of its own")
	}
	free = func() int {
		var s syscall.Statfs_t
		require.NoError(t, syscall.Statfs(dir, &s))
		return int(uint64(s.Bavail) * uint64(s.Bsize)) //nolint:gosec,unconvert // the types differ by system
	}
	space := free()
	require.True(t, space > 3<<20 && space <= 64<<20, "%d bytes are free: not a disk that a test may fill", space)
	return dir, free
}

// TestExportSmallDisk is TestExportDiskFull on a disk that is really full: a
// directory of WERBOT_TEST_SMALL_DIR, on a file system of 4 to 64 MiB of its own.
func TestExportSmallDisk(t *testing.T) {
	small, free := smallDisk(t)
	space := free()
	for name, c := range map[string]struct {
		data, files bool  // what lies on the small disk
		recordings  []int // chunks of each, a quarter of the disk long
	}{
		"temporary file":    {true, false, []int{6}},
		"archive":           {false, true, []int{1, 1, 1, 1, 1, 1}},
		"one disk, file":    {true, true, []int{6}},
		"one disk, archive": {true, true, []int{1, 1, 1, 1, 1, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			require.InDelta(t, space, free(), 1<<20, "the case before left nothing")
			r := newJobRig(t)
			data := filepath.Join(small, "data")
			t.Cleanup(func() { assert.NoError(t, os.RemoveAll(data)) })
			if c.data {
				r.dataDir = data
			}
			if c.files {
				r.files = filepath.Join(data, "recordings")
				r.install = recstore.NewFS(r.files)
				r.stores = r.replica(t)
			}
			r.worker = r.exports(r.stores)
			r.record(t, r.a, "fs", string(noise(1, space/16)))
			require.NoError(t, r.first(t), "control: a small export has the space")
			older, a := r.ofA, r.pending(t, r.a)
			for _, chunks := range c.recordings {
				r.record(t, r.a, "fs", slices.Repeat([]string{string(noise(2, space/4))}, chunks)...)
			}
			before := free()
			r.requireDiskFull(t, a, older, jobs.QueueOrgExport)
			assert.InDelta(t, before, free(), 256<<10, "the space is free again")
			b, err := r.stores.Bucket(t.Context(), r.b.ID, "fs", 1)
			require.NoError(t, err)
			_, err = b.Put(t.Context(), r.b.ID, r.b.Session, 0, noise(9, space/4))
			require.NoError(t, err, "a chunk of another organization has its space")
		})
	}
}

// TestExportUnfinishedFileAfterCrash: the unfinished archive that a server left in
// the file store when it crashed goes with the next attempt, or with the purge once
// no attempt can run any more.
func TestExportUnfinishedFileAfterCrash(t *testing.T) {
	t.Parallel()
	for name, again := range map[string]bool{"next attempt": true, "no attempt is left": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPurgeRig(t)
			r.exec(t, "UPDATE org_export SET status = 'running', store = 'fs', enc_key = 'org:00000000', object_key = $2 WHERE id = $1", r.ofA.ExportID, place(r.ofA))
			dir := filepath.Join(r.files, "orgs", exportPrefix(r.ofA))
			require.NoError(t, os.MkdirAll(dir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, ".0a1b.tmp"), []byte("cut off"), 0o600))
			if again {
				require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 2))
				assert.Equal(t, []string{"orgs/" + place(r.ofA)}, r.stored(t))
				return
			}
			r.exec(t, "DELETE FROM river_job WHERE args->>'export_id' = $1", r.ofA.ExportID.String())
			r.job(t, r.ofA, jobs.QueueOrgExport, "discarded", "6 hours 9 minutes")
			r.purge(t)
			assert.Equal(t, "failed interrupted object", r.row(t, r.ofA))
			assert.Len(t, r.stored(t), 1)
			r.exec(t, "UPDATE river_job SET attempted_at = now() - interval '6 hours 11 minutes' WHERE args->>'export_id' = $1", r.ofA.ExportID.String())
			r.purge(t)
			assert.Equal(t, "failed interrupted", r.row(t, r.ofA))
			assert.Empty(t, r.stored(t))
		})
	}
}
