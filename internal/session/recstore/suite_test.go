package recstore_test

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

func read(t *testing.T, s session.RecordingStore, org, sess uuid.UUID, seq int) string {
	t.Helper()
	rc, err := s.Get(t.Context(), org, sess, seq, "")
	require.NoError(t, err)
	defer rc.Close()
	b, err := io.ReadAll(rc)
	require.NoError(t, err)
	return string(b)
}

// put stores chunk seq and returns its version.
func put(t *testing.T, s session.RecordingStore, org, sess uuid.UUID, seq int, body string) string {
	t.Helper()
	v, err := s.Put(t.Context(), org, sess, seq, []byte(body))
	require.NoError(t, err)
	return v
}

// chunks lists chunks 0 … n-1 of the session by key.
func chunks(s session.RecordingStore, org, sess uuid.UUID, n int) []recordings.Object {
	objects := make([]recordings.Object, n)
	for seq := range objects {
		objects[seq].Key = s.Key(org, sess, seq)
	}
	return objects
}

func runSuite(t *testing.T, s session.RecordingStore) (org, sess uuid.UUID) {
	t.Helper()
	ctx := t.Context()
	org, sess = uuid.New(), uuid.New()
	put(t, s, org, sess, 0, "a")
	put(t, s, org, sess, 0, "b")
	assert.Equal(t, "b", read(t, s, org, sess, 0))

	_, err := s.Get(ctx, org, sess, 1, "")
	require.ErrorIs(t, err, fs.ErrNotExist)
	_, err = s.Get(ctx, uuid.New(), sess, 0, "")
	require.ErrorIs(t, err, fs.ErrNotExist)
	return org, sess
}

func TestFS(t *testing.T) {
	root := t.TempDir()
	org, sess := runSuite(t, recstore.NewFS(root))

	p := filepath.Join(root, session.ChunkKey(org, sess, 0))
	fi, err := os.Stat(p)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
	di, err := os.Stat(filepath.Dir(p))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), di.Mode().Perm())
	entries, err := os.ReadDir(filepath.Dir(p))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "no temp files left")
}

func TestFSRejectsBadKey(t *testing.T) {
	s := recstore.NewFS(t.TempDir())
	_, err := s.Put(t.Context(), uuid.New(), uuid.New(), -1, []byte("x"))
	require.Error(t, err)
	_, err = s.Put(t.Context(), uuid.Nil, uuid.New(), 0, []byte("x"))
	require.Error(t, err)
	_, err = s.Get(t.Context(), uuid.New(), uuid.Nil, 0, "")
	require.Error(t, err)
}

func checkS3Fake(t *testing.T, cfg config.RecordingsS3, f *fakes3.Server) {
	t.Helper()
	s, err := recstore.NewS3(t.Context(), cfg, nil, nil)
	require.NoError(t, err)
	org, sess := runSuite(t, s)
	assert.Contains(t, f.Lines(), "PUT /werbot-test/"+session.ChunkKey(org, sess, 0))
	assert.False(t, f.SawAWSChunked())
}

func TestS3Fake(t *testing.T) {
	f := fakes3.New(t)
	checkS3Fake(t, config.RecordingsS3{
		Endpoint: f.URL, Bucket: "werbot-test", Region: "us-east-1", AccessKey: "ak", SecretKey: "sk",
	}, f)
}

// emptyAWSConfig leaves the SDK the keys of the environment only.
func emptyAWSConfig(t *testing.T) {
	t.Helper()
	empty := filepath.Join(t.TempDir(), "empty")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	t.Setenv("AWS_ACCESS_KEY_ID", "ak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "sk")
	t.Setenv("AWS_CONFIG_FILE", empty)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", empty)
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_PROFILE", "")      // a developer profile is missing from the empty config
	t.Setenv("AWS_ENDPOINT_URL", "") // must not redirect calls away from the fake
}

func TestS3FakeDefaultCredentials(t *testing.T) {
	emptyAWSConfig(t)
	f := fakes3.New(t)
	checkS3Fake(t, config.RecordingsS3{Endpoint: f.URL, Bucket: "werbot-test", Region: "us-east-1"}, f)
}

func TestS3Real(t *testing.T) {
	ep := os.Getenv("WERBOT_TEST_S3_ENDPOINT")
	if ep == "" {
		t.Skip("WERBOT_TEST_S3_ENDPOINT not set")
	}
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint:  ep,
		Bucket:    os.Getenv("WERBOT_TEST_S3_BUCKET"),
		Region:    os.Getenv("WERBOT_TEST_S3_REGION"),
		AccessKey: os.Getenv("WERBOT_TEST_S3_ACCESS_KEY"),
		SecretKey: os.Getenv("WERBOT_TEST_S3_SECRET_KEY"),
	}, nil, nil)
	require.NoError(t, err)
	runSuite(t, s)
	checkDelete(t, s)
}

func TestOpenDefaultsToFS(t *testing.T) {
	dir := t.TempDir()
	s, kind, err := recstore.Open(t.Context(), config.RecordingsS3{}, dir, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, "fs", kind)
	org, sess := uuid.New(), uuid.New()
	put(t, s, org, sess, 0, "x")
	assert.FileExists(t, filepath.Join(dir, "recordings", session.ChunkKey(org, sess, 0)))
}

// TestPrefixedSuite runs the suite on stores with a key prefix.
func TestPrefixedSuite(t *testing.T) {
	eachBucket(t, func(t *testing.T, b recstore.Bucket) {
		runSuite(t, b.WithPrefix("orgs/"))
		checkDelete(t, b.WithPrefix("orgs/"))
	})
}

// checkDelete puts 3 chunks of a session and one of another, deletes the
// first session: its chunks are gone, the other stays, a repeat is nil.
func checkDelete(t *testing.T, s session.RecordingStore) {
	t.Helper()
	ctx := t.Context()
	org, sess, other := uuid.New(), uuid.New(), uuid.New()
	for seq := range 3 {
		put(t, s, org, sess, seq, "x")
	}
	put(t, s, org, other, 0, "y")
	require.NoError(t, s.Delete(ctx, org, sess, chunks(s, org, sess, 4)))
	for seq := range 3 {
		_, err := s.Get(ctx, org, sess, seq, "")
		require.ErrorIs(t, err, fs.ErrNotExist)
	}
	assert.Equal(t, "y", read(t, s, org, other, 0))
	require.NoError(t, s.Delete(ctx, org, sess, chunks(s, org, sess, 4)), "nothing left to delete")
	require.Error(t, s.Delete(ctx, uuid.Nil, sess, chunks(s, org, sess, 4)))
}

func TestStoreDelete(t *testing.T) {
	t.Run("fs", func(t *testing.T) {
		root := t.TempDir()
		s := recstore.NewFS(root)
		checkDelete(t, s)
		org, sess := uuid.New(), uuid.New()
		require.NoError(t, recstore.NewFS(filepath.Join(root, "missing")).Delete(t.Context(), org, sess, chunks(s, org, sess, 2)))
	})
	t.Run("s3", func(t *testing.T) {
		f := fakes3.New(t)
		s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
			Endpoint: f.URL, Bucket: "werbot-test", Region: "us-east-1", AccessKey: "ak", SecretKey: "sk",
		}, nil, nil)
		require.NoError(t, err)
		checkDelete(t, s)

		// 1500 chunks (plus the one a rolled-back ingest may have left) take two requests of at most 1000 keys.
		org, sess := uuid.New(), uuid.New()
		put(t, s, org, sess, 1500, "z")
		before := len(f.Lines())
		require.NoError(t, s.Delete(t.Context(), org, sess, chunks(s, org, sess, 1501)))
		assert.Equal(t, []string{"POST /werbot-test", "POST /werbot-test"}, f.Lines()[before:])
		assert.Equal(t, []int{1000, 501}, f.DeleteSizes()[len(f.DeleteSizes())-2:])
		_, err = s.Get(t.Context(), org, sess, 1500, "")
		require.ErrorIs(t, err, fs.ErrNotExist)
	})
}
