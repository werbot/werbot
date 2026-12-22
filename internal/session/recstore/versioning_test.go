package recstore_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

const (
	noStatus  = `<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"></VersioningConfiguration>`
	enabled   = `<VersioningConfiguration><Status>Enabled</Status></VersioningConfiguration>`
	suspended = `<VersioningConfiguration><Status>Suspended</Status></VersioningConfiguration>`
)

func refuse(param string, status int, code string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has(param) {
			return false
		}
		fakes3.Error(w, status, code)
		return true
	}
}

// TestDeletePrefixAsksForVersions: a store without a version listing deletes by
// key only when it says that the bucket keeps no versions, or does not know the
// question. A deletion by key on another one leaves every version behind.
func TestDeletePrefixAsksForVersions(t *testing.T) {
	for name, c := range map[string]struct {
		intercept func(http.ResponseWriter, *http.Request) bool
		ok        bool
	}{
		"no status":       {answer("versioning", noStatus), true},
		"not implemented": {refuse("versioning", http.StatusNotImplemented, "NotImplemented"), true},
		"501 only":        {refuse("versioning", http.StatusNotImplemented, "Whatever"), true},
		"enabled":         {answer("versioning", enabled), false},
		"suspended":       {answer("versioning", suspended), false},
		"denied":          {refuse("versioning", http.StatusForbidden, "AccessDenied"), false},
		"another refusal": {refuse("versioning", http.StatusBadRequest, "InvalidRequest"), false},
		"page":            {answer("versioning", "<html><body>sign in</body></html>"), false},
		"empty":           {answer("versioning", ""), false},
		"object listing":  {answer("versioning", "<ListBucketResult></ListBucketResult>"), false},
		"cut":             {answer("versioning", "<VersioningConfiguration><Status>Ena"), false},
		"unknown status":  {answer("versioning", "<VersioningConfiguration><Status>x</Status></VersioningConfiguration>"), false},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			f.NoVersions, f.Unversioned = true, true
			orgA, orgB := uuid.New(), uuid.New()
			orgObjects(t, s, orgA)
			orgObjects(t, s, orgB)
			f.Intercept = c.intercept
			deleted, locked, err := s.DeletePrefix(t.Context(), "orgs/"+orgA.String()+"/")
			assert.Zero(t, locked)
			assert.Equal(t, 2, f.Count("orgs/"+orgB.String()+"/"))
			if c.ok {
				require.NoError(t, err)
				assert.Equal(t, 2, deleted)
				assert.Zero(t, f.Count("orgs/"+orgA.String()+"/"))
				return
			}
			require.Error(t, err)
			assert.Zero(t, deleted)
			assert.Zero(t, deletionRequests(f.Lines()))
			assert.Equal(t, 2, f.Count("orgs/"+orgA.String()+"/"))
		})
	}
}

// TestDeletePrefixWithoutVersionListingOnVersions: no call of a repeated one
// deletes, or says that nothing is there, on a bucket that keeps versions.
func TestDeletePrefixWithoutVersionListingOnVersions(t *testing.T) {
	s, f := fakeStore(t)
	f.NoVersions = true
	org := uuid.New()
	orgObjects(t, s, org)
	for range 2 {
		deleted, _, err := s.DeletePrefix(t.Context(), "orgs/"+org.String()+"/")
		require.ErrorContains(t, err, "keeps versions")
		assert.Zero(t, deleted)
		assert.Equal(t, 2, f.Count("orgs/"))
	}
	assert.Zero(t, deletionRequests(f.Lines()))
}

// TestDeletePrefixByKeyMakesNoMarker: when the store says "no versions" and a
// deletion by key still answers with a delete marker or a version id, nothing
// counts as deleted and no more is sent.
func TestDeletePrefixByKeyMakesNoMarker(t *testing.T) {
	prefix := "orgs/" + uuid.NewString() + "/"
	for name, deletion := range map[string]string{
		"marker":     "",
		"version id": "<DeleteResult><Deleted><Key>" + prefix + "s/00000000.gz</Key><VersionId>3</VersionId></Deleted></DeleteResult>",
		"marker id":  "<DeleteResult><Deleted><Key>" + prefix + "s/00000000.gz</Key><DeleteMarkerVersionId>3</DeleteMarkerVersionId></Deleted></DeleteResult>",
	} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			f.NoVersions = true
			orgObjects(t, s, uuid.MustParse(strings.Split(prefix, "/")[1]))
			f.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				return answer("versioning", noStatus)(w, r) || deletion != "" && answer("delete", deletion)(w, r)
			}
			deleted, locked, err := s.DeletePrefix(t.Context(), prefix)
			require.ErrorContains(t, err, "keeps versions")
			assert.Zero(t, deleted+locked)
			assert.Equal(t, 1, deletionRequests(f.Lines()))
		})
	}
}
