package orglife

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// passed are the methods of a check that found nothing wrong: the last two are
// the listings of the versions and of the objects.
var passed = []string{"PUT", "GET", "POST", "GET", "GET"}

// asked makes f answer the requests with the query parameter param with do.
func (f *ownFake) asked(param string, do http.HandlerFunc) {
	f.Intercept = func(w http.ResponseWriter, q *http.Request) bool {
		if q.URL.Query().Has(param) {
			do(w, q)
		}
		return q.URL.Query().Has(param)
	}
}

func denied(w http.ResponseWriter, _ *http.Request) {
	fakes3.Error(w, http.StatusForbidden, "AccessDenied")
}

// requireRefused wants the settings of f refused with the error want, nothing
// changed for A or B, and nothing deleted but the object of the check.
func (r *storesRig) requireRefused(t *testing.T, f *ownFake, want string) {
	t.Helper()
	ofA, ofB := r.row(t, r.a.ID), r.row(t, r.b.ID)
	_, err := r.storage.Set(owner(t, r.a), f.settings(), testSecret)
	require.ErrorIs(t, err, apperr.ErrInvalidArgument)
	require.EqualError(t, err, "storage check failed: "+want)
	assert.Equal(t, ofA, r.row(t, r.a.ID))
	assert.Equal(t, ofB, r.row(t, r.b.ID))
	assert.Len(t, f.DeleteSizes(), 1, want)
}

// TestSetStorageNeedsLists: exports are deleted from a bucket by listing it, so
// a key that lacks one of the two rights to list is refused, and the answer names
// the right. So it is where a default retention keeps the object of the check.
func TestSetStorageNeedsLists(t *testing.T) {
	r := newStoresRig(t)
	r.set(t, r.b, r.fake.settings())
	retention := `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled><Rule><DefaultRetention>` +
		`<Mode>GOVERNANCE</Mode><Days>1</Days></DefaultRetention></Rule></ObjectLockConfiguration>`
	for param, right := range map[string]string{"versions": "s3:ListBucketVersions", "list-type": "s3:ListBucket"} {
		t.Run(right, func(t *testing.T) {
			f := newOwnFake(t)
			f.asked(param, denied)
			r.requireRefused(t, f, "list: AccessDenied (needs "+right+")")
			assert.Zero(t, f.Count(""))
			f.Intercept = nil
			assert.False(t, r.set(t, r.a, f.settings()).TestObjectLeft, "control: with the right it is accepted")

			f = newOwnFake(t)
			f.LockXML = retention
			refuse := true
			f.Intercept = func(w http.ResponseWriter, q *http.Request) bool {
				if q.Method == http.MethodGet && q.URL.Query().Has("versionId") { // the bucket locks what is written
					_, key, _ := strings.Cut(strings.TrimPrefix(q.URL.Path, "/"), "/")
					f.Find(key, "").Until = time.Now().Add(time.Hour)
				}
				if refuse && q.URL.Query().Has(param) {
					denied(w, q)
					return true
				}
				return false
			}
			r.requireRefused(t, f, "list: AccessDenied (needs "+right+")")
			refuse = false
			assert.True(t, r.set(t, r.a, f.settings()).TestObjectLeft, "control")
		})
	}
}

// TestSetStorageWithoutVersionListing: a store that has no listing of versions
// and keeps none is accepted, and needs the right to say so.
func TestSetStorageWithoutVersionListing(t *testing.T) {
	r := newStoresRig(t)
	f := newOwnFake(t)
	f.NoVersions, f.Unversioned = true, true
	r.set(t, r.a, f.settings())
	assert.Equal(t, []string{"PUT", "GET", "POST", "GET", "GET", "GET"}, f.methods())

	f = newOwnFake(t)
	f.NoVersions, f.Unversioned = true, true
	f.asked("versioning", denied)
	r.requireRefused(t, f, "list: AccessDenied (needs s3:GetBucketVersioning)")
}

// TestSetStorageLists: a listing that is longer than the few entries asked for,
// that never ends, that is none or that does not come is a failed check, and
// nothing that it names is deleted.
func TestSetStorageLists(t *testing.T) {
	r := newStoresRig(t)
	r.set(t, r.b, r.fake.settings())
	r.stores.checkWait = 300 * time.Millisecond
	entries := func(w http.ResponseWriter, prefix string, n int) {
		_, _ = fmt.Fprint(w, "<ListVersionsResult><IsTruncated>false</IsTruncated>")
		for i := range n {
			_, _ = fmt.Fprintf(w, "<Version><Key>%s%d</Key><VersionId>%01024d</VersionId></Version>", prefix, i, i) //nolint:gosec // the answer of a fake bucket
		}
		_, _ = fmt.Fprint(w, "</ListVersionsResult>")
	}
	for name, tt := range map[string]struct {
		do   http.HandlerFunc
		want string
	}{
		"eleven":    {func(w http.ResponseWriter, q *http.Request) { entries(w, q.URL.Query().Get("prefix"), 11) }, "request failed"},
		"thousand":  {func(w http.ResponseWriter, q *http.Request) { entries(w, q.URL.Query().Get("prefix"), 1000) }, "request failed"},
		"elsewhere": {func(w http.ResponseWriter, _ *http.Request) { entries(w, "of-the-customer/", 1) }, "request failed"},
		"page":      {func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, "<html></html>") }, "not an S3 answer"},
		"silence":   {func(_ http.ResponseWriter, q *http.Request) { <-q.Context().Done() }, "timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOwnFake(t)
			f.asked("versions", tt.do)
			r.requireRefused(t, f, "list: "+tt.want)
			assert.Equal(t, passed[:4], f.methods(), "asked once")
		})
	}
}
