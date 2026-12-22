package recstore_test

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// orgObjects puts two objects of the organization under orgs/ and one under
// the layout of v1.2.0.
func orgObjects(t *testing.T, b recstore.Bucket, org uuid.UUID) {
	t.Helper()
	putObject(t, b, "orgs/"+org.String()+"/s/00000000.gz", "a")
	putObject(t, b, "orgs/"+org.String()+"/s/manifest.json", "b")
	putObject(t, b, org.String()+"/s/00000000.gz", "c")
}

func assertOrg(t *testing.T, b recstore.Bucket, org uuid.UUID, newLayout, oldLayout bool) {
	t.Helper()
	for key, want := range map[string]bool{
		"orgs/" + org.String() + "/s/00000000.gz": newLayout, "orgs/" + org.String() + "/s/manifest.json": newLayout,
		org.String() + "/s/00000000.gz": oldLayout,
	} {
		_, err := object(t, b, key)
		if want {
			assert.NoError(t, err, key)
		} else {
			assert.ErrorIs(t, err, fs.ErrNotExist, key)
		}
	}
}

func TestDeletePrefix(t *testing.T) {
	eachBucket(t, func(t *testing.T, b recstore.Bucket) {
		orgA, orgB := uuid.New(), uuid.New()
		orgObjects(t, b, orgA)
		orgObjects(t, b, orgB)

		deleted, locked, err := b.DeletePrefix(t.Context(), "orgs/"+orgA.String()+"/")
		require.NoError(t, err)
		assert.Equal(t, 2, deleted)
		assert.Zero(t, locked)
		assertOrg(t, b, orgA, false, true)
		assertOrg(t, b, orgB, true, true)

		deleted, _, err = b.DeletePrefix(t.Context(), orgA.String()+"/")
		require.NoError(t, err)
		assert.Equal(t, 1, deleted)
		assertOrg(t, b, orgA, false, false)
		assertOrg(t, b, orgB, true, true)

		deleted, locked, err = b.DeletePrefix(t.Context(), orgA.String()+"/")
		require.NoError(t, err, "nothing left to delete")
		assert.Zero(t, deleted+locked)
	})
}

func TestDeletePrefixVersions(t *testing.T) {
	s, f := fakeStore(t)
	f.PageSize = 1 // every page ends inside the versions of a key
	orgA, orgB := uuid.New(), uuid.New()
	orgObjects(t, s, orgA)
	orgObjects(t, s, orgB)
	prefix := "orgs/" + orgA.String() + "/"
	putObject(t, s, prefix+"s/00000000.gz", "a2")                             // a second version
	require.NoError(t, s.DeleteObject(t.Context(), prefix+"s/manifest.json")) // a delete marker
	kept := recordings.Object{Key: prefix + "s/locked.gz"}
	putObject(t, s, kept.Key, "locked")
	putObject(t, s, prefix+"s/held.gz", "held")
	held := recordings.Object{Key: prefix + "s/held.gz"}
	require.NoError(t, s.Retain(t.Context(), kept, recordings.ModeCompliance, time.Now().Add(time.Hour)))
	require.NoError(t, s.LegalHold(t.Context(), held, true))
	others := f.Count("orgs/"+orgB.String()+"/") + f.Count(orgB.String()+"/") + f.Count(orgA.String()+"/")

	deleted, locked, err := s.DeletePrefix(t.Context(), prefix)
	require.NoError(t, err)
	assert.Equal(t, 4, deleted, "two versions, a manifest version and its marker")
	assert.Equal(t, 2, locked)
	assert.Equal(t, 2, f.Count(prefix), "only the locked versions stay")
	assert.Equal(t, others, f.Count("orgs/"+orgB.String()+"/")+f.Count(orgB.String()+"/")+f.Count(orgA.String()+"/"))
	assertNoBypass(t, f)
}

// TestDeletePrefixRefusalNotALock: a refused deletion counts as locked only
// when the version is locked; any other refusal is an error.
func TestDeletePrefixRefusalNotALock(t *testing.T) {
	s, f := fakeStore(t)
	org := uuid.New()
	orgObjects(t, s, org)
	f.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has("delete") {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(`<DeleteResult><Error><Key>orgs/` + org.String() + `/s/00000000.gz</Key><VersionId>1</VersionId><Code>AccessDenied</Code></Error></DeleteResult>`))
		return true
	}
	_, locked, err := s.DeletePrefix(t.Context(), "orgs/"+org.String()+"/")
	require.ErrorContains(t, err, "AccessDenied")
	assert.Zero(t, locked)
}

func TestDeletePrefixRefusesWide(t *testing.T) {
	orgA, orgB := uuid.New(), uuid.New()
	a := orgA.String()
	s, f := fakeStore(t)
	for name, b := range map[string]recstore.Bucket{"fs": recstore.NewFS(t.TempDir()), "s3": s} {
		t.Run(name, func(t *testing.T) {
			orgObjects(t, b, orgA)
			orgObjects(t, b, orgB)
			before := len(f.Lines())
			for _, prefix := range []string{
				"", "/", ".", "./", "orgs/", "orgs", "orgs/" + a, "/" + a + "/", a + "//", "orgs//" + a + "/",
				"orgs/../" + a + "/", a + "/../", uuid.Nil.String() + "/", "{" + a + "}/", "urn:uuid:" + a + "/",
				strings.ReplaceAll(a, "-", "") + "/", strings.ToUpper(a) + "/", "x-" + a + "/",
			} {
				deleted, locked, err := b.DeletePrefix(t.Context(), prefix)
				assert.Error(t, err, "%q", prefix)
				assert.Zero(t, deleted+locked, "%q", prefix)
			}
			_, _, err := b.WithPrefix("x").DeletePrefix(t.Context(), a+"/")
			assert.Error(t, err, "a bucket prefix without its slash")
			assert.Len(t, f.Lines(), before, "no request")
			assertOrg(t, b, orgA, true, true)
			assertOrg(t, b, orgB, true, true)
		})
	}
}

// TestDeletePrefixUnreadableListing: a listing that cannot be read deletes
// nothing; TestDeletePrefixStopsAtBadPage has the later pages.
func TestDeletePrefixUnreadableListing(t *testing.T) {
	orgA, orgB := uuid.New(), uuid.New()
	list := func(body string) func(http.ResponseWriter, *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if !r.URL.Query().Has("versions") {
				return false
			}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(body))
			return true
		}
	}
	for name, c := range map[string]struct {
		intercept func(http.ResponseWriter, *http.Request) bool
	}{
		"refused": {func(w http.ResponseWriter, r *http.Request) bool {
			if !r.URL.Query().Has("versions") {
				return false
			}
			fakes3.Error(w, http.StatusForbidden, "AccessDenied")
			return true
		}},
		"truncated without a marker": {list(`<ListVersionsResult><Version><Key>orgs/` + orgA.String() + `/s/manifest.json</Key><VersionId>2</VersionId></Version><IsTruncated>true</IsTruncated></ListVersionsResult>`)},
		"key outside the prefix":     {list(`<ListVersionsResult><Version><Key>orgs/` + orgB.String() + `/s/manifest.json</Key><VersionId>5</VersionId></Version></ListVersionsResult>`)},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			orgObjects(t, s, orgA)
			orgObjects(t, s, orgB)
			f.Intercept = c.intercept
			deleted, locked, err := s.DeletePrefix(t.Context(), "orgs/"+orgA.String()+"/")
			require.Error(t, err)
			assert.Zero(t, deleted+locked)
			assert.Empty(t, f.DeleteSizes(), "no deletion request")
			assert.Equal(t, 6, f.Count("orgs/")+f.Count(orgA.String()+"/")+f.Count(orgB.String()+"/"))
		})
	}
	t.Run("fs", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every directory")
		}
		root := t.TempDir()
		s := recstore.NewFS(root)
		orgObjects(t, s, orgA)
		closed := filepath.Join(root, "orgs", orgA.String(), "s")
		require.NoError(t, os.Chmod(closed, 0))
		t.Cleanup(func() { _ = os.Chmod(closed, 0o700) }) //nolint:gosec // a directory needs its x bit
		putObject(t, s, "orgs/"+orgA.String()+"/a-first", "x")
		deleted, _, err := s.DeletePrefix(t.Context(), "orgs/"+orgA.String()+"/")
		require.Error(t, err)
		assert.Zero(t, deleted)
		require.NoError(t, os.Chmod(closed, 0o700)) //nolint:gosec // as above
		assertOrg(t, s, orgA, true, true)
		assert.FileExists(t, filepath.Join(root, "orgs", orgA.String(), "a-first"))
	})
}

// TestFSDeletePrefixFollowsNoLink: a link on the way to the prefix is refused.
func TestFSDeletePrefixFollowsNoLink(t *testing.T) {
	orgA, orgB := uuid.New(), uuid.New()
	root := t.TempDir()
	s := recstore.NewFS(root)
	orgObjects(t, s, orgB)
	require.NoError(t, os.Symlink(orgB.String(), filepath.Join(root, "orgs", orgA.String())))
	require.NoError(t, os.Symlink("orgs", filepath.Join(root, "alias")))
	for _, prefix := range []string{"orgs/" + orgA.String() + "/", "alias/" + orgB.String() + "/"} {
		_, _, err := s.DeletePrefix(t.Context(), prefix)
		assert.Error(t, err, prefix)
	}
	assertOrg(t, s, orgB, true, true)
}

func TestParseKey(t *testing.T) {
	org, sess := uuid.New(), uuid.New()
	s := recstore.NewFS(t.TempDir())
	for _, key := range []string{s.Key(org, sess, 3), s.ManifestKey(org, sess), s.WithPrefix("orgs/").Key(org, sess, 0), "a/b/" + s.Key(org, sess, 0)} {
		o, i, ok := recstore.ParseKey(key)
		require.True(t, ok, key)
		assert.Equal(t, org, o, key)
		assert.Equal(t, sess, i, key)
	}
	for _, key := range []string{
		"", org.String() + "/" + sess.String(), org.String() + "/" + sess.String() + "/", "x/" + sess.String() + "/f",
		org.String() + "/x/f", uuid.Nil.String() + "/" + sess.String() + "/f", "{" + org.String() + "}/" + sess.String() + "/f",
		org.String() + "/" + sess.String() + "/f/g",
	} {
		_, _, ok := recstore.ParseKey(key)
		assert.False(t, ok, "%q", key)
	}
}
