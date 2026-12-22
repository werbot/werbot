package recstore_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// deadlines records which requests carry a time limit.
type deadlines struct {
	mu   sync.Mutex
	seen map[string]bool // "METHOD query" → has a deadline
}

func (d *deadlines) RoundTrip(r *http.Request) (*http.Response, error) {
	_, ok := r.Context().Deadline()
	d.mu.Lock()
	d.seen[r.Method+" "+r.URL.RawQuery] = ok
	d.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

// TestPutObjectHasDeadlines: every request of an upload has its own limit.
func TestPutObjectHasDeadlines(t *testing.T) {
	for name, c := range map[string]struct {
		body string
		fail bool
		want int
	}{"one part": {"ab", false, 1}, "multipart": {"abcdefgh", false, 4}, "aborted": {"abcdefgh", true, 4}} {
		t.Run(name, func(t *testing.T) {
			f := fakes3.New(t)
			d := &deadlines{seen: map[string]bool{}}
			s := bucketAt(t, f.URL, &http.Client{Transport: d}, io.Discard)
			recstore.SetParts(s, 4, 10)
			if c.fail {
				f.Intercept = failPart2
			}
			_, err := s.PutObject(t.Context(), "o", strings.NewReader(c.body))
			assert.Equal(t, c.fail, err != nil)
			assert.Len(t, d.seen, c.want)
			for request, limited := range d.seen {
				assert.True(t, limited, request)
			}
		})
	}
}

func failPart2(w http.ResponseWriter, r *http.Request) bool {
	if r.URL.Query().Get("partNumber") != "2" {
		return false
	}
	fakes3.Error(w, http.StatusForbidden, "AccessDenied")
	return true
}

// TestPutObjectAborts: the parts go also when the caller is gone, and a refused
// abort is in the error.
func TestPutObjectAborts(t *testing.T) {
	t.Run("caller canceled", func(t *testing.T) {
		s, f := fakeStore(t)
		recstore.SetParts(s, 4, 10)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		f.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
			if r.URL.Query().Get("partNumber") == "2" {
				cancel()
				<-r.Context().Done()
				return true
			}
			return false
		}
		_, err := s.PutObject(ctx, "o", strings.NewReader("abcdefgh"))
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, f.Uploads())
	})
	t.Run("refused", func(t *testing.T) {
		s, f := fakeStore(t)
		recstore.SetParts(s, 4, 10)
		f.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodDelete {
				fakes3.Error(w, http.StatusForbidden, "AbortDenied")
				return true
			}
			return failPart2(w, r)
		}
		_, err := s.PutObject(t.Context(), "o", strings.NewReader("abcdefgh"))
		require.ErrorContains(t, err, "AccessDenied")
		require.ErrorContains(t, err, "abort upload: AbortDenied")
	})
}

// TestOwnBucketCompleteWaits: an own bucket may take long to join the parts of an
// upload; for the answer to any other request it has no longer than before.
func TestOwnBucketCompleteWaits(t *testing.T) {
	const wait = 200 * time.Millisecond
	f := fakes3.New(t)
	var slow string
	f.Intercept = func(_ http.ResponseWriter, r *http.Request) bool {
		q := r.URL.Query()
		request := map[bool]string{q.Has("uploads"): "create", q.Has("partNumber"): "part",
			r.Method == http.MethodPost && q.Has("uploadId"): "complete"}[true]
		if request == slow {
			select {
			case <-time.After(3 * wait):
			case <-r.Context().Done():
			}
		}
		return false
	}
	s := bucketAt(t, f.URL, &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: wait}}, io.Discard)
	recstore.SetParts(s, 4, 10)
	for _, slow = range []string{"complete", "part", "create"} {
		_, err := s.PutObject(t.Context(), slow, strings.NewReader("abcdefgh"))
		if slow == "complete" {
			require.NoError(t, err)
			got, err := object(t, s, slow)
			require.NoError(t, err)
			assert.Equal(t, "abcdefgh", got)
			continue
		}
		require.Error(t, err, slow)
		assert.Equal(t, "timeout", errorCodeOf(t, err), slow)
		assert.Nil(t, f.Find(slow, ""))
	}
}

// TestPutObjectTooLarge: a caller can tell that another try is of no use.
func TestPutObjectTooLarge(t *testing.T) {
	s, f := fakeStore(t)
	recstore.SetParts(s, 4, 2)
	_, err := s.PutObject(t.Context(), "fits", strings.NewReader("abcdefgh"))
	require.NoError(t, err)
	_, err = s.PutObject(t.Context(), "o", strings.NewReader("abcdefghi"))
	require.ErrorIs(t, err, recstore.ErrTooLarge)
	assert.Zero(t, f.Uploads())
	assert.Nil(t, f.Find("o", ""))
}
