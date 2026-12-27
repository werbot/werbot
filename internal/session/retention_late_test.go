package session_test

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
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

// TestRetentionLateChunks: a gateway sends the rest of a recording that is due, and the
// finish too, while retention deletes the objects it read. All of it is refused until the
// recording is gone, and nothing of it is in the bucket.
func TestRetentionLateChunks(t *testing.T) {
	a, _, p, ofA, _ := twoBuckets(t)
	gz, hashes := makeChunks(t, 2)
	require.NoError(t, a.ingest(t, 0, hashes[0], gz[0]))
	a.endedAgo(t, "2 days")
	a.keep1Day(t)
	named := a.named(t, p)
	require.NotNil(t, ofA.Find(named[0].Key, named[0].Version), "positive control: the chunk is there")
	asked := 0
	ofA.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost {
			asked++
			assert.ErrorIs(t, a.ingest(t, 1, hashes[1], gz[1]), apperr.ErrResourceExhausted)
			assert.ErrorIs(t, a.finish(t, 1, int64(len(gz[0])), hashes[0]), apperr.ErrResourceExhausted)
		}
		return false
	}
	n, err := a.retain(t, p, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, 2, asked, "the objects, then what a transaction may have left")
	assert.False(t, a.hasRecording(t))
	assert.Zero(t, a.objects(ofA))
	require.ErrorIs(t, a.ingest(t, 1, hashes[1], gz[1]), apperr.ErrFailedPrecondition)
	assert.Zero(t, a.objects(ofA))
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
