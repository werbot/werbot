package recstore_test

import (
	"crypto/md5" //nolint:gosec // checks the Content-MD5 header the store sends
	"encoding/base64"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

var _ session.ObjectLocker = (*recstore.S3)(nil)

func fakeStore(t *testing.T) (*recstore.S3, *fakes3.Server) {
	t.Helper()
	f := fakes3.New(t)
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint: f.URL, Bucket: "werbot-test", Region: "us-east-1", AccessKey: "ak", SecretKey: "sk",
	}, nil, nil)
	require.NoError(t, err)
	return s, f
}

func readVersion(t *testing.T, s session.RecordingStore, org, sess uuid.UUID, seq int, v string) (string, error) {
	t.Helper()
	rc, err := s.Get(t.Context(), org, sess, seq, v)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	return string(b), err
}

func TestObjectKeys(t *testing.T) {
	org, sess := uuid.New(), uuid.New()
	assert.Equal(t, org.String()+"/"+sess.String()+"/manifest.json", session.ManifestKey(org, sess))
	assert.Equal(t, org.String()+"/"+sess.String()+"/00000007.gz", session.ChunkKey(org, sess, 7))
}

func TestS3VersionedPutGet(t *testing.T) {
	s, _ := fakeStore(t)
	org, sess := uuid.New(), uuid.New()
	assert.Equal(t, "1", put(t, s, org, sess, 1, "first"))
	assert.Equal(t, "2", put(t, s, org, sess, 1, "second"))
	got, err := readVersion(t, s, org, sess, 1, "1")
	require.NoError(t, err)
	assert.Equal(t, "first", got, "a pinned version reads its own body")
	assert.Equal(t, "second", read(t, s, org, sess, 1), "no version reads the latest")
}

func TestS3PutSendsContentMD5(t *testing.T) {
	s, f := fakeStore(t)
	org, sess := uuid.New(), uuid.New()
	put(t, s, org, sess, 0, "chunk")
	v, err := s.PutManifest(t.Context(), org, sess, []byte(`{"version":1}`))
	require.NoError(t, err)
	assert.Equal(t, "2", v)
	var puts int
	for _, r := range f.Requests() {
		if !strings.HasPrefix(r.Line, "PUT ") {
			continue
		}
		puts++
		sum := md5.Sum(r.Body) //nolint:gosec // see import
		assert.Equal(t, base64.StdEncoding.EncodeToString(sum[:]), r.Header.Get("Content-MD5"), r.Line)
		for name := range r.Header {
			assert.NotContains(t, strings.ToLower(name), "x-amz-checksum-", "Content-MD5 only, no extra checksum: %s", r.Line)
		}
	}
	assert.Equal(t, 2, puts)
	assert.Contains(t, f.Lines(), "PUT /werbot-test/"+session.ManifestKey(org, sess))
}

func TestS3LockConfig(t *testing.T) {
	const enabled = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled>`
	cases := []struct {
		name string
		xml  string
		code int
		want recordings.LockConfig
		err  string // "" no error; else ErrLockUnsupported with this text
	}{
		{name: "no configuration", want: recordings.LockConfig{}},
		{name: "configuration not enabled", xml: `<ObjectLockConfiguration><ObjectLockEnabled></ObjectLockEnabled>` +
			`<Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Days>1</Days></DefaultRetention></Rule></ObjectLockConfiguration>`, want: recordings.LockConfig{}},
		{name: "enabled without rule", xml: enabled + `</ObjectLockConfiguration>`, want: recordings.LockConfig{Enabled: true}},
		{name: "days", xml: enabled + `<Rule><DefaultRetention><Mode>COMPLIANCE</Mode><Days>365</Days></DefaultRetention></Rule></ObjectLockConfiguration>`,
			want: recordings.LockConfig{Enabled: true, DefaultMode: recordings.ModeCompliance, DefaultRetention: 8760 * time.Hour}},
		{name: "years", xml: enabled + `<Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Years>1</Years></DefaultRetention></Rule></ObjectLockConfiguration>`,
			want: recordings.LockConfig{Enabled: true, DefaultMode: recordings.ModeGovernance, DefaultRetention: 8760 * time.Hour}},
		{name: "not implemented", code: 501, err: "the storage does not implement the S3 Object Lock API (SeaweedFS 3.94 or later is required)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, f := fakeStore(t)
			f.LockXML, f.LockCode = c.xml, c.code
			lc, err := s.LockConfig(t.Context())
			if c.err != "" {
				require.ErrorIs(t, err, recordings.ErrLockUnsupported)
				assert.Contains(t, err.Error(), c.err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.want, lc)
			assert.Equal(t, []string{"GET /werbot-test"}, f.Lines())
		})
	}
	t.Run("other error", func(t *testing.T) {
		s, f := fakeStore(t)
		f.LockCode = 403
		_, err := s.LockConfig(t.Context())
		require.Error(t, err)
		assert.NotErrorIs(t, err, recordings.ErrLockUnsupported)
	})
	t.Run("cloudflare r2", func(t *testing.T) {
		s, f := fakeStore(t)
		_, err := s.LockConfig(t.Context())
		require.NoError(t, err, "control: the fake answers")
		before := len(f.Lines())
		recstore.SetEndpointName(s, "https://acc.R2.cloudflarestorage.com")
		_, err = s.LockConfig(t.Context())
		require.ErrorIs(t, err, recordings.ErrLockUnsupported)
		assert.Contains(t, err.Error(), "Cloudflare R2 does not support the S3 Object Lock API; use AWS S3 or SeaweedFS 3.94 or later")
		assert.Len(t, f.Lines(), before, "no request")
	})
}

func TestS3RetainAndLegalHold(t *testing.T) {
	s, f := fakeStore(t)
	org, sess := uuid.New(), uuid.New()
	o := recordings.Object{Key: session.ChunkKey(org, sess, 0), Version: put(t, s, org, sess, 0, "x")}
	until := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)

	require.NoError(t, s.Retain(t.Context(), o, recordings.ModeCompliance, until))
	r := f.Requests()[len(f.Requests())-1]
	assert.Equal(t, "PUT /werbot-test/"+o.Key, r.Line)
	assert.Contains(t, r.Query, "retention")
	assert.Contains(t, r.Query, "versionId=1")
	assert.Contains(t, string(r.Body), "<Mode>COMPLIANCE</Mode>")
	assert.Contains(t, string(r.Body), "<RetainUntilDate>2030-01-02T03:04:05Z</RetainUntilDate>")
	assert.NotEmpty(t, r.Header.Get("X-Amz-Checksum-Crc32"), "the SDK checksums required-checksum operations")
	v := f.Find(o.Key, "1")
	assert.Equal(t, recordings.ModeCompliance, v.Mode)
	assert.True(t, until.Equal(v.Until))

	for _, on := range []bool{true, false} {
		require.NoError(t, s.LegalHold(t.Context(), o, on))
		r = f.Requests()[len(f.Requests())-1]
		assert.Contains(t, r.Query, "legal-hold")
		assert.Contains(t, r.Query, "versionId=1")
		assert.Equal(t, on, f.Find(o.Key, "1").Hold)
		assert.NotEmpty(t, r.Header.Get("X-Amz-Checksum-Crc32"))
	}

	before := len(f.Lines())
	require.ErrorContains(t, s.Retain(t.Context(), o, "strict", until), `invalid mode "strict"`)
	assert.Len(t, f.Lines(), before, "an invalid mode sends no request")
	assertNoBypass(t, f)
}

// TestS3NeverBypassesGovernance: no request of any store call carries the
// governance bypass header, also when a governance lock refuses a delete.
func TestS3NeverBypassesGovernance(t *testing.T) {
	s, f := fakeStore(t)
	f.LockXML = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>`
	org, sess := uuid.New(), uuid.New()
	o := recordings.Object{Key: session.ChunkKey(org, sess, 0), Version: put(t, s, org, sess, 0, "x")}
	_, err := s.LockConfig(t.Context())
	require.NoError(t, err)
	require.NoError(t, s.Retain(t.Context(), o, recordings.ModeGovernance, time.Now().Add(time.Hour)))
	require.NoError(t, s.LegalHold(t.Context(), o, true))
	require.NoError(t, s.LegalHold(t.Context(), o, false))
	require.ErrorContains(t, s.Delete(t.Context(), org, sess, []recordings.Object{o}), "AccessDenied")
	assert.Equal(t, "x", read(t, s, org, sess, 0), "the governance lock keeps the version")
	assertNoBypass(t, f)
}

func assertNoBypass(t *testing.T, f *fakes3.Server) {
	t.Helper()
	require.NotEmpty(t, f.Requests())
	for _, r := range f.Requests() {
		assert.Empty(t, r.Header.Values("X-Amz-Bypass-Governance-Retention"), r.Line)
	}
}

func TestS3DeleteVersions(t *testing.T) {
	s, f := fakeStore(t)
	org, sess := uuid.New(), uuid.New()
	k0 := recordings.Object{Key: session.ChunkKey(org, sess, 0), Version: put(t, s, org, sess, 0, "a")}
	k1 := recordings.Object{Key: session.ChunkKey(org, sess, 1), Version: put(t, s, org, sess, 1, "b")}
	v, err := s.PutManifest(t.Context(), org, sess, []byte("{}"))
	require.NoError(t, err)
	manifest := recordings.Object{Key: session.ManifestKey(org, sess), Version: v}
	require.NoError(t, s.Retain(t.Context(), k1, recordings.ModeCompliance, time.Now().Add(time.Hour)))

	err = s.Delete(t.Context(), org, sess, []recordings.Object{k0, k1, manifest})
	require.EqualError(t, err, "recstore: delete "+k1.Key+": AccessDenied")
	require.ErrorIs(t, err, recstore.ErrRefused)
	body := string(f.Requests()[len(f.Requests())-1].Body)
	for _, o := range []recordings.Object{k0, k1, manifest} {
		assert.Contains(t, body, "<Key>"+o.Key+"</Key><VersionId>"+o.Version+"</VersionId>")
	}
	assert.Nil(t, f.Find(k0.Key, k0.Version), "unlocked version deleted")
	_, err = readVersion(t, s, org, sess, 0, k0.Version)
	require.ErrorIs(t, err, fs.ErrNotExist, "a deleted version reads as missing")
	assert.Nil(t, f.Find(manifest.Key, manifest.Version), "manifest version deleted")
	got, err := readVersion(t, s, org, sess, 1, k1.Version)
	require.NoError(t, err)
	assert.Equal(t, "b", got, "locked version kept")

	put(t, s, org, sess, 2, "c")
	require.NoError(t, s.Delete(t.Context(), org, sess, []recordings.Object{{Key: session.ChunkKey(org, sess, 2)}}))
	assert.NotContains(t, string(f.Requests()[len(f.Requests())-1].Body), "VersionId", "no version deletes by key")

	before := len(f.Lines())
	require.NoError(t, s.Delete(t.Context(), org, sess, nil))
	assert.Len(t, f.Lines(), before, "no objects, no request")

	other := put(t, s, org, uuid.New(), 0, "d")
	foreign := recordings.Object{Key: session.ChunkKey(org, uuid.New(), 0), Version: other}
	require.ErrorContains(t, s.Delete(t.Context(), org, sess, []recordings.Object{{Key: session.ChunkKey(org, sess, 3)}, foreign}), "not an object of recording")
	assert.Len(t, f.Lines(), before+1, "an object of another recording refuses the call without a request")
}

func TestFSStoreVersions(t *testing.T) {
	root := t.TempDir()
	s := recstore.NewFS(root)
	org, sess := uuid.New(), uuid.New()
	assert.Empty(t, put(t, s, org, sess, 0, "a"))
	got, err := readVersion(t, s, org, sess, 0, "x")
	require.NoError(t, err)
	assert.Equal(t, "a", got, "the version is ignored")

	v, err := s.PutManifest(t.Context(), org, sess, []byte(`{"version":1}`))
	require.NoError(t, err)
	assert.Empty(t, v)
	b, err := fs.ReadFile(os.DirFS(root), session.ManifestKey(org, sess))
	require.NoError(t, err)
	assert.JSONEq(t, `{"version":1}`, string(b))
	fi, err := os.Stat(filepath.Join(root, session.ManifestKey(org, sess)))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())

	_, ok := any(s).(session.ObjectLocker)
	assert.False(t, ok, "the file system cannot lock objects")
}
