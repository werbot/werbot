package session_test

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// named are the objects in the own bucket of e that its recording names.
func (e recEnv) named(t *testing.T, p lockable) (out []recordings.Object) {
	t.Helper()
	var chunks []string
	var manifest *string
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT chunk_versions, manifest_version FROM recording WHERE session_id = $1", e.sid).Scan(&chunks, &manifest))
	own := p.own[e.f.OrgID]
	for seq, version := range chunks {
		out = append(out, recordings.Object{Key: own.Key(e.f.OrgID, e.sid, seq), Version: version})
	}
	if manifest != nil {
		out = append(out, recordings.Object{Key: own.ManifestKey(e.f.OrgID, e.sid), Version: *manifest})
	}
	return out
}

// TestRetentionLateChunks: a gateway sends the rest of a recording that is due,
// and the finish too, while retention deletes the objects it read. The row stays,
// for it names the new ones; the next pass takes them all.
func TestRetentionLateChunks(t *testing.T) {
	for name, finish := range map[string]bool{"chunks": false, "chunks and finish": true} {
		t.Run(name, func(t *testing.T) {
			a, _, p, ofA, _ := twoBuckets(t)
			locks := session.NewLocks()
			locks.Add(&fakeHook{}, on)
			a = a.withJobs(t, p, locks)
			gz, hashes := makeChunks(t, 3)
			require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
			a.endedAgo(t, "2 days")
			a.keep1Day(t)
			var once sync.Once
			ofA.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost {
					once.Do(func() {
						assert.NoError(t, a.ingest(t, 1, hashes[1], gz[1]))
						assert.NoError(t, a.ingest(t, 2, hashes[2], gz[2]))
						if finish {
							assert.NoError(t, a.finish(t, 3, sumLen(gz), hashes[2]))
						}
					})
				}
				return false
			}
			n, err := a.retain(t, p, locks)
			require.NoError(t, err)
			assert.Zero(t, n)
			assert.True(t, a.hasRecording(t))
			named := a.named(t, p)
			require.NotNil(t, ofA.Find(named[2].Key, named[2].Version), "positive control: the late objects are there")
			if finish {
				a.lockJob(t, "completed")
			}
			n, err = a.retain(t, p, locks)
			require.NoError(t, err)
			assert.Equal(t, 1, n)
			assert.False(t, a.hasRecording(t))
			for _, o := range named {
				assert.Nil(t, ofA.Find(o.Key, o.Version), o)
			}
		})
	}
}

// TestRetentionLateFinish: only the finish comes while retention deletes the
// chunks. The number of chunks is the same, the manifest object is new.
func TestRetentionLateFinish(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	gz, hashes := makeChunks(t, 2)
	a.ingestAll(t, gz, hashes)
	a.endedAgo(t, "2 days")
	a.keep1Day(t)
	var once sync.Once
	ofA.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			once.Do(func() { assert.NoError(t, a.finish(t, 2, sumLen(gz), hashes[1])) })
		}
		return false
	}
	n, err := a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.True(t, a.hasRecording(t))
	manifest := a.named(t, p)[2]
	require.NotNil(t, ofA.Find(manifest.Key, manifest.Version))
	n, err = a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Nil(t, ofA.Find(manifest.Key, manifest.Version))
}

// TestRetentionManifestWithoutRow: the manifest of a finish that rolled back after
// its upload is not in the row. It goes with the recording, by key.
func TestRetentionManifestWithoutRow(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	inFS, own := a.old(t, p, "fs", 1, "2 days"), a.old(t, p, bucketA, 1, "2 days")
	a.exec(t, "UPDATE recording SET manifest_version = NULL, manifest_signature = NULL WHERE org_id = $1", a.f.OrgID)
	a.keep1Day(t)
	store, err := p.For(t.Context(), a.f.OrgID, "fs", 1)
	require.NoError(t, err)
	manifest := func() error {
		rc, err := store.(interface {
			GetObject(context.Context, string) (io.ReadCloser, error)
		}).GetObject(t.Context(), session.ManifestKey(a.f.OrgID, inFS.sid))
		if err == nil {
			return rc.Close()
		}
		return err
	}
	require.NoError(t, manifest(), "positive control")
	n, err := a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, n)
	require.ErrorIs(t, manifest(), fs.ErrNotExist)
	assert.Equal(t, []int{1, 2}, ofA.DeleteSizes(), "the chunk, then the next chunk and the manifest")
	assert.Nil(t, ofA.Find(p.own[a.f.OrgID].ManifestKey(a.f.OrgID, own.sid), ""))
}
