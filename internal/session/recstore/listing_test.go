package recstore_test

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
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

// answer replaces the answer of the requests that carry the query parameter.
func answer(param, body string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has(param) {
			return false
		}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = w.Write([]byte(body))
		return true
	}
}

// deletionRequests counts the DeleteObjects requests.
func deletionRequests(lines []string) (n int) {
	for _, l := range lines {
		if strings.HasPrefix(l, "POST ") {
			n++
		}
	}
	return n
}

// TestDeletePrefixForeignAnswer: an answer that is not a listing is not "nothing
// there", and one that is not a delete result is not "all deleted".
func TestDeletePrefixForeignAnswer(t *testing.T) {
	const html = "<html><body>sign in</body></html>"
	for name, intercept := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"object listing":        answer("versions", `<ListBucketResult><Contents><Key>x</Key></Contents></ListBucketResult>`),
		"object listing, whole": answer("versions", `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>x</Key></Contents></ListBucketResult>`),
		"page":                  answer("versions", html),
		"empty":                 answer("versions", ""),
		"both empty, more to come": func(w http.ResponseWriter, r *http.Request) bool {
			return answer("versions", `<ListVersionsResult><IsTruncated>false</IsTruncated></ListVersionsResult>`)(w, r) ||
				answer("list-type", `<ListBucketResult><KeyCount>0</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>t</NextContinuationToken></ListBucketResult>`)(w, r)
		},
		"every listing": func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet {
				return false
			}
			_, _ = w.Write([]byte(html))
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			org := uuid.New()
			orgObjects(t, s, org)
			f.Intercept = intercept
			deleted, locked, err := s.DeletePrefix(t.Context(), "orgs/"+org.String()+"/")
			require.Error(t, err)
			assert.Zero(t, deleted+locked)
			assert.Zero(t, deletionRequests(f.Lines()))
			assert.Equal(t, 2, f.Count("orgs/"))
		})
	}
	org := uuid.New()
	first := "orgs/" + org.String() + "/s/00000000.gz"
	refusal := "<Error><Key>" + first + "</Key><VersionId>1</VersionId><Code>InternalError</Code></Error>"
	for name, c := range map[string]struct {
		body    string
		deleted int
	}{
		"empty":           {"", 0},
		"page":            {html, 0},
		"three for one":   {"<DeleteResult>" + refusal + refusal + refusal + "</DeleteResult>", 0},
		"one of two":      {"<DeleteResult><Deleted><Key>" + first + "</Key><VersionId>1</VersionId></Deleted></DeleteResult>", 1},
		"another version": {"<DeleteResult><Deleted><Key>" + first + "</Key><VersionId>9</VersionId></Deleted></DeleteResult>", 0},
		"no version id":   {"<DeleteResult><Deleted><Key>" + first + "</Key></Deleted></DeleteResult>", 0},
		"another marker":  {"<DeleteResult><Deleted><Key>" + first + "</Key><DeleteMarker>true</DeleteMarker><DeleteMarkerVersionId>9</DeleteMarkerVersionId></Deleted></DeleteResult>", 0},
		"twice the same":  {"<DeleteResult><Deleted><Key>" + first + "</Key><VersionId>1</VersionId></Deleted><Deleted><Key>" + first + "</Key><VersionId>1</VersionId></Deleted></DeleteResult>", 1},
	} {
		t.Run("deletion "+name, func(t *testing.T) {
			s, f := fakeStore(t)
			orgObjects(t, s, org)
			f.Intercept = answer("delete", c.body)
			deleted, locked, err := s.DeletePrefix(t.Context(), "orgs/"+org.String()+"/")
			require.Error(t, err)
			assert.Equal(t, c.deleted, deleted)
			assert.Zero(t, locked)
		})
	}
}

// TestDeletePrefixRepeatedPage: a store that sends a page again after its
// deletion is not asked for ever.
func TestDeletePrefixRepeatedPage(t *testing.T) {
	org := uuid.New()
	key := "orgs/" + org.String() + "/s/manifest.json"
	page := func(marker string) string {
		return fmt.Sprintf(`<ListVersionsResult><Version><Key>%s</Key><VersionId>1</VersionId></Version><IsTruncated>true</IsTruncated><NextKeyMarker>%s</NextKeyMarker></ListVersionsResult>`, key, marker)
	}
	objects := func(token string) string {
		return fmt.Sprintf(`<ListBucketResult><Contents><Key>%s</Key></Contents><KeyCount>1</KeyCount><IsTruncated>true</IsTruncated><NextContinuationToken>%s</NextContinuationToken></ListBucketResult>`, key, token)
	}
	for name, c := range map[string]struct {
		noVersions bool
		next       func(r *http.Request) string
	}{
		"same page": {false, func(*http.Request) string { return page("m") }},
		"two pages": {false, func(r *http.Request) string {
			return page(map[string]string{"": "a", "a": "b", "b": "a"}[r.URL.Query().Get("key-marker")])
		}},
		"same token": {true, func(*http.Request) string { return objects("t") }},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			f.NoVersions, f.Unversioned = c.noVersions, c.noVersions
			param := "versions"
			if c.noVersions {
				param = "list-type"
			}
			f.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				return r.URL.Query().Has(param) && answer(param, c.next(r))(w, r)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, _, err := s.DeletePrefix(ctx, "orgs/"+org.String()+"/")
			require.Error(t, err)
			require.NoError(t, ctx.Err(), "stopped by the store, not by the deadline")
			require.NotErrorIs(t, err, recstore.ErrUnfinished)
			assert.LessOrEqual(t, len(f.Lines()), 5)
			assert.Equal(t, 1, deletionRequests(f.Lines()))
		})
	}
}

// TestDeletePrefixWithoutVersionListing: a store that does not implement the
// version listing is listed by objects; every deletion is confirmed as before.
func TestDeletePrefixWithoutVersionListing(t *testing.T) {
	s, f := fakeStore(t)
	f.NoVersions, f.Unversioned, f.PageSize = true, true, 1
	orgA, orgB := uuid.New(), uuid.New()
	orgObjects(t, s, orgA)
	orgObjects(t, s, orgB)
	deleted, locked, err := s.DeletePrefix(t.Context(), "orgs/"+orgA.String()+"/")
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	assert.Zero(t, locked)
	assert.Zero(t, f.Count("orgs/"+orgA.String()+"/"))
	assert.Equal(t, 2, f.Count("orgs/"+orgB.String()+"/"))
	assertOrg(t, s, orgA, false, true)
	assertOrg(t, s, orgB, true, true)
	deleted, _, err = s.DeletePrefix(t.Context(), "orgs/"+orgA.String()+"/")
	require.NoError(t, err)
	assert.Zero(t, deleted)

	prefix := "orgs/" + orgB.String() + "/"
	for name, body := range map[string]string{
		"not a listing":      "<html/>",
		"truncated":          `<ListBucketResult><KeyCount>0</KeyCount><IsTruncated>true</IsTruncated></ListBucketResult>`,
		"key outside prefix": `<ListBucketResult><Contents><Key>` + orgB.String() + `/s/00000000.gz</Key></Contents><KeyCount>1</KeyCount></ListBucketResult>`,
	} {
		before := deletionRequests(f.Lines())
		f.Intercept = answer("list-type", body)
		_, _, err := s.DeletePrefix(t.Context(), prefix)
		assert.Error(t, err, name)
		assert.Equal(t, before, deletionRequests(f.Lines()), name)
	}
	assertOrg(t, s, orgB, true, true)
}

// TestDeletePrefixFallbackOnlyWhenUnknown: any other failure of the version
// listing deletes nothing and lists nothing else.
func TestDeletePrefixFallbackOnlyWhenUnknown(t *testing.T) {
	s, f := fakeStore(t)
	org := uuid.New()
	orgObjects(t, s, org)
	f.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has("versions") {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	_, _, err := s.DeletePrefix(t.Context(), "orgs/"+org.String()+"/")
	require.Error(t, err)
	assertNoObjectListing(t, f)
	assert.Zero(t, deletionRequests(f.Lines()))

	// The first page is served, so the store knows the listing.
	f.PageSize, f.Intercept = 1, fromListing(2, func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Error(w, http.StatusNotImplemented, "NotImplemented")
		return true
	})
	deleted, _, err := s.DeletePrefix(t.Context(), "orgs/"+org.String()+"/")
	require.ErrorContains(t, err, "NotImplemented")
	assert.Equal(t, 1, deleted, "the first page")
	assert.Equal(t, 1, f.Count("orgs/"))
	assertNoObjectListing(t, f)
}

func assertNoObjectListing(t *testing.T, f *fakes3.Server) {
	t.Helper()
	for _, r := range f.Requests() {
		assert.NotContains(t, r.Query, "list-type")
	}
}

// TestDeletePrefixLocks: any refusal of a locked version counts as locked; an
// expired retention is no lock.
func TestDeletePrefixLocks(t *testing.T) {
	for name, c := range map[string]struct {
		until  time.Duration
		locked int
	}{"in force": {time.Hour, 1}, "expired": {-time.Hour, 0}} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			org := uuid.New()
			o := recordings.Object{Key: org.String() + "/s/held.gz"}
			putObject(t, s, o.Key, "x")
			require.NoError(t, s.Retain(t.Context(), o, recordings.ModeGovernance, time.Now().Add(c.until)))
			f.Intercept = answer("delete", "<DeleteResult><Error><Key>"+o.Key+"</Key><VersionId>1</VersionId><Code>ObjectLocked</Code></Error></DeleteResult>")
			_, locked, err := s.DeletePrefix(t.Context(), org.String()+"/")
			assert.Equal(t, c.locked, locked)
			assert.Equal(t, c.locked == 0, err != nil, "%v", err)
		})
	}
}

// TestDeletePrefixStopsAtRequestError: after a failed request no further batch
// is sent.
func TestDeletePrefixStopsAtRequestError(t *testing.T) {
	s, f := fakeStore(t)
	org := uuid.New()
	for i := range 1001 {
		putObject(t, s, fmt.Sprintf("%s/s/%d", org, i), "x")
	}
	f.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has("delete") {
			return false
		}
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	_, _, err := s.DeletePrefix(t.Context(), org.String()+"/")
	require.Error(t, err)
	assert.Equal(t, 1, deletionRequests(f.Lines()))
	_, err = object(t, s, org.String()+"/s/0")
	assert.NotErrorIs(t, err, fs.ErrNotExist)
}
