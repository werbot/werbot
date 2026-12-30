package recstore_test

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// failures checks the failed requests in reg by operation, 0 for one that want leaves out.
func failures(t *testing.T, reg *metrics.Registry, want map[string]int) {
	t.Helper()
	var series []string
	for _, operation := range []string{"PutObject", "GetObject", "CreateMultipartUpload", "UploadPart", "CompleteMultipartUpload"} {
		series = append(series, fmt.Sprintf(`{operation="%s"} %d`, operation, want[operation]))
	}
	assert.ElementsMatch(t, series, seriesOf(t, reg, "werbot_recording_store_failures_total"))
}

// status answers each request with an error document.
func status(code int, word string) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Error(w, code, word)
		return true
	}
}

// TestInstallationStoreCountsFailures: each attempt without an answer or with a status of
// 500 and more is counted, and no other answer. The SDK makes three attempts.
func TestInstallationStoreCountsFailures(t *testing.T) {
	for name, tc := range map[string]struct {
		answer     func(http.ResponseWriter, *http.Request) bool
		puts, gets int
		failed     bool
	}{
		"503":       {answer: status(http.StatusServiceUnavailable, "SlowDown"), puts: 3, gets: 3, failed: true},
		"500":       {answer: status(http.StatusInternalServerError, "InternalError"), puts: 3, gets: 3, failed: true},
		"no answer": {answer: func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) }, puts: 3, gets: 3, failed: true},
		"404":       {answer: status(http.StatusNotFound, "NoSuchKey"), failed: true},
		"403":       {answer: status(http.StatusForbidden, "AccessDenied"), failed: true},
		"success":   {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := fakes3.New(t)
			s := openInstallation(t, staticKeys(f.URL))
			failures(t, s.reg, nil)
			org, sess := uuid.New(), uuid.New()
			put(t, s, org, sess, 0, "x")
			f.Intercept = tc.answer
			_, putErr := s.Put(t.Context(), org, sess, 1, []byte("x"))
			rc, getErr := s.Get(t.Context(), org, sess, 0, "")
			if getErr == nil {
				require.NoError(t, rc.Close())
			}
			assert.Equal(t, tc.failed, putErr != nil, "%v", putErr)
			assert.Equal(t, tc.failed, getErr != nil, "%v", getErr)
			failures(t, s.reg, map[string]int{"PutObject": tc.puts, "GetObject": tc.gets})
		})
	}
}

// TestInstallationStoreCountsParts: an upload in parts counts each of its requests. A
// success of the first and the last has no ETag header in S3 either, so it is not unusual.
func TestInstallationStoreCountsParts(t *testing.T) {
	for operation, tc := range map[string]struct {
		query string
		fail  int32 // attempts
	}{
		"CreateMultipartUpload":   {query: "uploads", fail: 3},
		"UploadPart":              {query: "partNumber", fail: 1}, // stays counted when the next attempt succeeds
		"CompleteMultipartUpload": {query: "uploadId", fail: 3},
		"none":                    {},
	} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			f := fakes3.New(t)
			s := openInstallation(t, staticKeys(f.URL))
			recstore.SetParts(s.S3, 5<<20, 2)
			var failed atomic.Int32
			f.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				ours := r.URL.Query().Has(tc.query) && (tc.query != "uploadId" || r.Method == http.MethodPost)
				return ours && failed.Add(1) <= tc.fail && status(http.StatusServiceUnavailable, "SlowDown")(w, r)
			}
			_, err := s.PutObject(t.Context(), "o", strings.NewReader(strings.Repeat("x", 6<<20)))
			assert.Equal(t, tc.fail == 3, err != nil, "%v", err)
			failures(t, s.reg, map[string]int{operation: int(tc.fail)})
			assert.NotContains(t, s.logs.String(), unusualLine)
		})
	}
}

// hanging takes each request and never answers.
type hanging struct{}

func (hanging) RoundTrip(r *http.Request) (*http.Response, error) {
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// TestInstallationStoreCountsHanging: a request that waited long enough counts, whoever
// ended it. One that ended sooner does not.
func TestInstallationStoreCountsHanging(t *testing.T) {
	limit := func(d time.Duration) func(context.Context) (context.Context, context.CancelFunc) {
		return func(ctx context.Context) (context.Context, context.CancelFunc) { return context.WithTimeout(ctx, d) }
	}
	gone := func(d time.Duration) func(context.Context) (context.Context, context.CancelFunc) {
		return func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(d, cancel)
			return ctx, cancel
		}
	}
	put := func(ctx context.Context, s *recstore.S3) error {
		_, err := s.Put(ctx, uuid.New(), uuid.New(), 0, []byte("x"))
		return err
	}
	get := func(ctx context.Context, s *recstore.S3) error {
		_, err := s.GetObject(ctx, "o")
		return err
	}
	for name, tc := range map[string]struct {
		until func(context.Context) (context.Context, context.CancelFunc)
		do    func(context.Context, *recstore.S3) error
		want  map[string]int
	}{
		"caller gone":          {gone(4 * time.Second), put, nil},
		"short limit":          {limit(time.Millisecond), get, nil},
		"gateway gives up":     {gone(10 * time.Second), put, map[string]int{"PutObject": 1}},
		"limit of the gateway": {limit(10 * time.Second), put, map[string]int{"PutObject": 1}},
		"idle":                 {context.WithCancel, get, map[string]int{"GetObject": 1}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reg := metrics.NewRegistry()
				s, err := recstore.NewS3(t.Context(), staticKeys("http://bucket.example.test"), nil, nil,
					recstore.WatchedOver(&http.Client{Transport: hanging{}}, reg, slog.New(slog.DiscardHandler)))
				require.NoError(t, err)
				ctx, cancel := tc.until(t.Context())
				defer cancel()
				require.Error(t, tc.do(ctx, s))
				failures(t, reg, tc.want)
			})
		})
	}
}
