package orglife

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// noVersionIDs makes f answer a PUT without a version id, as S3 does for a bucket
// that never had versions.
func (f *ownFake) noVersionIDs(t *testing.T) {
	t.Helper()
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		rec := httptest.NewRecorder()
		f.Config.Handler.ServeHTTP(rec, q)
		rec.Header().Del("X-Amz-Version-Id")
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	t.Cleanup(front.Close)
	f.url = front.URL
}

// refuseVersion makes f answer method as S3 does to a key that may not touch a
// version by its id. A deletion is refused inside an answer with status 200.
func (f *ownFake) refuseVersion(method string) {
	f.Intercept = func(w http.ResponseWriter, q *http.Request) bool {
		requests := f.Requests()
		deletion := strings.Contains(string(requests[len(requests)-1].Body), "<VersionId>")
		switch {
		case q.Method != method || !deletion && !q.URL.Query().Has("versionId"):
			return false
		case deletion:
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte("<DeleteResult><Error><Code>AccessDenied</Code></Error></DeleteResult>"))
		default:
			fakes3.Error(w, http.StatusForbidden, "AccessDenied")
		}
		return true
	}
}

// TestSetStorageNeedsVersions: recordings are read and deleted by version, so a
// key that may not do so in a versioned bucket fails the check, which names the
// request, and changes nothing. Without versions it needs no such right.
func TestSetStorageNeedsVersions(t *testing.T) {
	t.Parallel()
	r := newStoresRig(t)
	r.set(t, r.b, r.fake.settings())
	ofB := r.row(t, r.b.ID)
	for method, tt := range map[string]struct {
		want string
		left int
	}{http.MethodGet: {"get: AccessDenied", 0}, http.MethodPost: {"delete: AccessDenied", 1}} {
		f := newOwnFake(t)
		f.refuseVersion(method)
		_, err := r.storage.Set(owner(t, r.a), f.settings(), testSecret)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, method)
		require.EqualError(t, err, "storage check failed: "+tt.want)
		assert.Equal(t, tt.left, f.Count(""), method)
		assert.Empty(t, r.row(t, r.a.ID), method)

		plain := newOwnFake(t)
		plain.Unversioned = true
		plain.refuseVersion(method)
		plain.noVersionIDs(t)
		assert.False(t, r.set(t, r.a, plain.settings()).TestObjectLeft, method)
		assert.Equal(t, passed, plain.methods(), method)
		assert.Zero(t, plain.Count(""), method)
		_, err = r.storage.Delete(owner(t, r.a))
		require.NoError(t, err)
	}
	assert.Equal(t, ofB, r.row(t, r.b.ID))
}

// TestSetStorageObjectLeft: a default retention refuses the deletion of the
// object, which is no failure, and the answer says that it stays. Without one a
// refused deletion is a failed check, also when the lock configuration cannot be
// read. Where the deletion works nothing stays and the configuration is not read.
func TestSetStorageObjectLeft(t *testing.T) {
	// Not parallel: it sets a time limit that load can use up.
	r := newStoresRig(t)
	const lock = `<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled>%s</ObjectLockConfiguration>`
	const rule = `<Rule><DefaultRetention><Mode>GOVERNANCE</Mode><Days>1</Days></DefaultRetention></Rule>`
	for name, tt := range map[string]struct {
		xml  string
		code int
		left bool
	}{
		"no lock":           {},
		"lock without rule": {xml: fmt.Sprintf(lock, "")},
		"not implemented":   {code: http.StatusNotImplemented},
		"default retention": {xml: fmt.Sprintf(lock, rule), left: true},
		"refused":           {code: http.StatusForbidden},
	} {
		f := newOwnFake(t)
		f.LockXML, f.LockCode = tt.xml, tt.code
		assert.False(t, r.set(t, r.a, f.settings()).TestObjectLeft, name)
		assert.Zero(t, f.Count(""), name)
		assert.Equal(t, passed, f.methods(), name)

		f.Intercept = func(_ http.ResponseWriter, q *http.Request) bool {
			if q.Method == http.MethodGet && q.URL.Query().Has("versionId") { // the bucket locks what is written
				_, key, _ := strings.Cut(strings.TrimPrefix(q.URL.Path, "/"), "/")
				f.Find(key, "").Until = time.Now().Add(time.Hour)
			}
			return false
		}
		out, err := r.storage.Set(owner(t, r.a), f.settings(), testSecret)
		if tt.left {
			require.NoError(t, err, name)
		} else {
			require.EqualError(t, err, "storage check failed: delete: AccessDenied", name)
		}
		assert.Equal(t, tt.left, out.TestObjectLeft, name)
		assert.Equal(t, 1, f.Count(""), name)
	}

	// a deletion that got no answer is not one that a lock refused
	r.stores.checkWait = 300 * time.Millisecond
	f := newOwnFake(t)
	f.LockXML = fmt.Sprintf(lock, rule)
	f.Intercept = func(_ http.ResponseWriter, q *http.Request) bool {
		if q.Method == http.MethodPost {
			<-q.Context().Done()
		}
		return q.Method == http.MethodPost
	}
	_, err := r.storage.Set(owner(t, r.a), f.settings(), testSecret)
	require.EqualError(t, err, "storage check failed: delete: timeout")
}
