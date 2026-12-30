package recstore_test

import (
	"io/fs"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// queries are the queries of the requests to f, and the bodies of the deletions.
func queries(f *fakes3.Server) string {
	var b strings.Builder
	for _, r := range f.Requests() {
		b.WriteString(r.Query + "\n")
		if strings.Contains(r.Query, "delete") {
			b.Write(r.Body)
		}
	}
	return b.String()
}

// TestR2: R2 gives a version to what is written and then answers 501 to it. An
// object there is addressed by its key, also with the version of an old recording.
func TestR2(t *testing.T) {
	f := fakes3.New(t)
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint: fakes3.R2Endpoint, Bucket: fakes3.Bucket, Region: "auto", AccessKey: "ak", SecretKey: "sk",
	}, f.R2Client(), nil)
	require.NoError(t, err)
	org, sess := uuid.New(), uuid.New()
	version := put(t, s, org, sess, 0, "x")
	require.Len(t, version, 32, "R2 names a version")
	got, err := readVersion(t, s, org, sess, 0, version)
	require.NoError(t, err)
	assert.Equal(t, "x", got)

	require.NoError(t, s.Delete(t.Context(), org, sess, []recordings.Object{{Key: s.Key(org, sess, 0), Version: version}}))
	_, err = readVersion(t, s, org, sess, 0, version)
	require.ErrorIs(t, err, fs.ErrNotExist)

	f.PageSize = 2
	for seq := range 5 {
		put(t, s, org, sess, seq, "x")
	}
	deleted, locked, err := s.DeletePrefix(t.Context(), org.String()+"/")
	require.NoError(t, err)
	assert.Equal(t, []int{5, 0, 0}, []int{deleted, locked, f.Count("")})
	assert.NotContains(t, strings.ToLower(queries(f)), "version", "R2 is not asked for versions")
}

// TestR2Address: only the addresses of R2, those of a jurisdiction too, go
// without versions. Every other storage gets the version of each object.
func TestR2Address(t *testing.T) {
	for endpoint, r2 := range map[string]bool{
		"https://acc.r2.cloudflarestorage.com":         true,
		"https://acc.eu.r2.cloudflarestorage.com":      true,
		"https://acc.fedramp.r2.cloudflarestorage.com": true,
		"https://ACC.R2.CloudflareStorage.com:443":     true,
		"":                                      false, // AWS
		"https://s3.eu-central-1.amazonaws.com": false,
		"https://nbg1.your-objectstorage.com":   false,
		"https://r2.cloudflarestorage.com.example.test":     false,
		"https://notr2.cloudflarestorage.com":               false,
		"https://example.test/acc.r2.cloudflarestorage.com": false,
	} {
		s, f := fakeStore(t)
		recstore.SetEndpointName(s, endpoint)
		org, sess := uuid.New(), uuid.New()
		first := put(t, s, org, sess, 0, "first")
		put(t, s, org, sess, 0, "second")
		got, err := readVersion(t, s, org, sess, 0, first)
		require.NoError(t, err)
		assert.Equal(t, map[bool]string{true: "second", false: "first"}[r2], got, endpoint)
		require.NoError(t, s.Delete(t.Context(), org, sess, []recordings.Object{{Key: s.Key(org, sess, 0), Version: first}}))
		assert.Equal(t, !r2, strings.Contains(queries(f), "<VersionId>"+first+"</VersionId>"), endpoint)
		assert.Equal(t, !r2, strings.Contains(queries(f), "versionId="+first), endpoint)
	}
}
