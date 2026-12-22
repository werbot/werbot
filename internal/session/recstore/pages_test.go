package recstore_test

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// atListings lets h answer the version listings of the numbers first to last.
func atListings(first, last int64, h func(http.ResponseWriter, *http.Request) bool) func(http.ResponseWriter, *http.Request) bool {
	var n atomic.Int64 // the handler of a request that was cut may still run
	return func(w http.ResponseWriter, r *http.Request) bool {
		if !r.URL.Query().Has("versions") {
			return false
		}
		i := n.Add(1)
		return first <= i && i <= last && h(w, r)
	}
}

// fromListing lets h answer the version listings from the number first on.
func fromListing(first int64, h func(http.ResponseWriter, *http.Request) bool) func(http.ResponseWriter, *http.Request) bool {
	return atListings(first, math.MaxInt64, h)
}

// numbered puts n objects <prefix>s/<name>0 … under prefix.
func numbered(t *testing.T, s *recstore.S3, prefix, name string, n int) (objects []recordings.Object) {
	t.Helper()
	for i := range n {
		o := recordings.Object{Key: fmt.Sprintf("%ss/%s%d", prefix, name, i)}
		putObject(t, s, o.Key, "x")
		objects = append(objects, o)
	}
	return objects
}

// pagedOrgs is a store with pages of two and five objects of each of two organizations.
func pagedOrgs(t *testing.T) (s *recstore.S3, f *fakes3.Server, a, b string) {
	t.Helper()
	s, f = fakeStore(t)
	f.PageSize = 2
	a, b = "orgs/"+uuid.NewString()+"/", "orgs/"+uuid.NewString()+"/"
	numbered(t, s, a, "o", 5)
	numbered(t, s, b, "o", 5)
	return s, f, a, b
}

// TestDeletePrefixPageByPage: a page is deleted before the next one is asked
// for, and a call that ctx or the time limit ends keeps what it did: the next
// one goes on.
func TestDeletePrefixPageByPage(t *testing.T) {
	hang := func(_ http.ResponseWriter, r *http.Request) bool { <-r.Context().Done(); return true }
	for name, stop := range map[string]func(s *recstore.S3, f *fakes3.Server, cancel func()){
		"ctx": func(_ *recstore.S3, f *fakes3.Server, cancel func()) {
			f.Intercept = atListings(3, 3, func(w http.ResponseWriter, r *http.Request) bool { cancel(); return hang(w, r) })
		},
		"time limit": func(s *recstore.S3, f *fakes3.Server, _ func()) {
			recstore.SetDeleteLimits(s, time.Minute, 2*time.Second)
			f.Intercept = atListings(3, 3, hang)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, f, a, b := pagedOrgs(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stop(s, f, cancel)
			deleted, _, err := s.DeletePrefix(ctx, a)
			require.ErrorIs(t, err, recstore.ErrUnfinished)
			assert.Equal(t, 4, deleted, "two pages")
			assert.Equal(t, 1, f.Count(a))

			deleted, _, err = s.DeletePrefix(t.Context(), a)
			require.NoError(t, err)
			assert.Equal(t, 1, deleted)
			assert.Zero(t, f.Count(a))
			assert.Equal(t, 5, f.Count(b))
		})
	}
	t.Run("all", func(t *testing.T) {
		s, f, a, b := pagedOrgs(t)
		deleted, _, err := s.DeletePrefix(t.Context(), a)
		require.NoError(t, err)
		assert.Equal(t, 5, deleted)
		assert.Equal(t, []int{2, 2, 1}, f.DeleteSizes())
		assert.Zero(t, f.Count(a))
		assert.Equal(t, 5, f.Count(b))
	})
}

// TestDeletePrefixHangIsAFault: one request that hangs is a timeout, not a call
// that ran out of time.
func TestDeletePrefixHangIsAFault(t *testing.T) {
	s, f, a, _ := pagedOrgs(t)
	recstore.SetDeleteLimits(s, time.Second, time.Minute)
	f.Intercept = fromListing(2, func(_ http.ResponseWriter, r *http.Request) bool { <-r.Context().Done(); return true })
	deleted, _, err := s.DeletePrefix(t.Context(), a)
	require.ErrorContains(t, err, "timeout")
	require.NotErrorIs(t, err, recstore.ErrUnfinished)
	assert.Equal(t, 2, deleted)
}

// TestDeletePrefixStopsAtBadPage: nothing of a page that cannot be read, or that
// names something else, is deleted, and nothing after it; the page before it is gone.
func TestDeletePrefixStopsAtBadPage(t *testing.T) {
	entry := func(key, version string) string {
		return "<Version><Key>" + key + "</Key><VersionId>" + version + "</VersionId></Version>"
	}
	const whole = "<IsTruncated>false</IsTruncated>"
	for name, c := range map[string]struct {
		body    func(a, b string) string
		message string
	}{
		"another organization": {func(a, b string) string { return entry(a+"s/o2", "3") + entry(b+"s/o0", "6") + whole }, "outside the prefix"},
		"another layout":       {func(a, _ string) string { return entry(strings.TrimPrefix(a, "orgs/")+"s/o2", "3") + whole }, "outside the prefix"},
		"recording of another": {func(a, b string) string {
			return entry(a+"s/o2", "3") + entry(a+strings.TrimPrefix(b, "orgs/")+uuid.NewString()+"/00000000.gz", "9") + whole
		}, "another organization"},
		"no key":     {func(a, _ string) string { return entry(a+"s/o2", "3") + entry("", "4") + whole }, "outside the prefix"},
		"no version": {func(a, _ string) string { return entry(a+"s/o2", "3") + entry(a+"s/o3", "") + whole }, "without a version"},
		"no version of a marker": {func(a, _ string) string {
			return "<DeleteMarker><Key>" + a + "s/o3</Key></DeleteMarker>" + whole
		}, "without a version"},
		"not a listing": {func(a, _ string) string { return entry(a+"s/o2", "3") }, "not a version listing"},
		"no marker":     {func(a, _ string) string { return entry(a+"s/o2", "3") + "<IsTruncated>true</IsTruncated>" }, "does not advance"},
		"truncated and empty": {func(string, string) string {
			return "<IsTruncated>true</IsTruncated><NextKeyMarker>m</NextKeyMarker>"
		}, "does not advance"},
		"refused": {nil, "AccessDenied"},
	} {
		t.Run(name, func(t *testing.T) {
			s, f, a, b := pagedOrgs(t)
			h := refuse("versions", http.StatusForbidden, "AccessDenied")
			if c.body != nil {
				h = answer("versions", "<ListVersionsResult>"+c.body(a, b)+"</ListVersionsResult>")
			}
			f.Intercept = fromListing(2, h)
			deleted, locked, err := s.DeletePrefix(t.Context(), a)
			require.ErrorContains(t, err, c.message)
			require.NotErrorIs(t, err, recstore.ErrUnfinished)
			assert.Equal(t, 2, deleted)
			assert.Zero(t, locked)
			assert.Equal(t, 1, deletionRequests(f.Lines()), "the first page only")
			assert.Equal(t, 3, f.Count(a))
			assert.Equal(t, 5, f.Count(b))
		})
	}
}

// TestDeletePrefixLockedFirstPages: pages of locked versions are passed over
// with the marker, once each, and what lies behind them goes.
func TestDeletePrefixLockedFirstPages(t *testing.T) {
	s, f, a, b := pagedOrgs(t)
	for _, o := range numbered(t, s, a, "a-held", 5) {
		require.NoError(t, s.LegalHold(t.Context(), o, true))
	}
	before := len(f.Lines())
	deleted, locked, err := s.DeletePrefix(t.Context(), a)
	require.NoError(t, err)
	assert.Equal(t, 5, deleted)
	assert.Equal(t, 5, locked)
	assert.Equal(t, 5, f.Count(a))
	assert.Equal(t, 5, f.Count(b))
	assert.LessOrEqual(t, len(f.Lines())-before, 40)
	holds := 0
	for _, r := range f.Requests()[before:] {
		if strings.Contains(r.Query, "legal-hold") {
			holds++
		}
	}
	assert.Equal(t, 5, holds, "the lock of a version is read once")

	deleted, locked, err = s.DeletePrefix(t.Context(), a)
	require.NoError(t, err)
	assert.Zero(t, deleted)
	assert.Equal(t, 5, locked)
}

// TestDeletePrefixLockedPagesRepeat: a store that leads in a circle through
// locked pages is an error, not an endless call.
func TestDeletePrefixLockedPagesRepeat(t *testing.T) {
	for name, next := range map[string]map[string]string{
		"same page": {"": "x", "x": "x"}, "two pages": {"": "x", "x": "y", "y": "x"}, "back to the first": {"": "x", "x": "y", "y": ""},
	} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			a := uuid.NewString() + "/"
			held := numbered(t, s, a, "held", 2)
			for _, o := range held {
				require.NoError(t, s.LegalHold(t.Context(), o, true))
			}
			f.Intercept = fromListing(1, func(w http.ResponseWriter, r *http.Request) bool {
				at := r.URL.Query().Get("key-marker")
				i := 0
				if at == "x" {
					i = 1
				}
				return answer("versions", fmt.Sprintf(`<ListVersionsResult><Version><Key>%s</Key><VersionId>%d</VersionId></Version>`+
					`<IsTruncated>true</IsTruncated><NextKeyMarker>%s</NextKeyMarker></ListVersionsResult>`, held[i].Key, i+1, next[at]))(w, r)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			_, _, err := s.DeletePrefix(ctx, a)
			require.ErrorContains(t, err, "does not advance")
			require.NoError(t, ctx.Err(), "stopped by the store, not by the deadline")
		})
	}
}

// TestDeletePrefixListsFromTheFront: what appears behind the marker while the
// pages after it go is deleted too.
func TestDeletePrefixListsFromTheFront(t *testing.T) {
	s, f, a, b := pagedOrgs(t)
	for _, o := range numbered(t, s, a, "a-held", 2) {
		require.NoError(t, s.LegalHold(t.Context(), o, true))
	}
	late := false
	f.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("key-marker") != "" && !late {
			late = true
			putObject(t, s, a+"s/a-early", "late")
		}
		return false
	}
	deleted, locked, err := s.DeletePrefix(t.Context(), a)
	require.NoError(t, err)
	require.True(t, late)
	assert.Equal(t, 6, deleted)
	assert.Equal(t, 2, locked)
	assert.Equal(t, 2, f.Count(a))
	assert.Equal(t, 5, f.Count(b))
}
