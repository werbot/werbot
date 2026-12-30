package recstore_test

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// installation is the store of an installation as a server opens it.
type installation struct {
	*recstore.S3
	reg  *metrics.Registry
	logs bytes.Buffer
}

func openInstallation(t *testing.T, cfg config.RecordingsS3) *installation {
	t.Helper()
	i := &installation{reg: metrics.NewRegistry()}
	store, kind, err := recstore.Open(t.Context(), cfg, "", slog.New(slog.NewTextHandler(&i.logs, nil)), i.reg)
	require.NoError(t, err)
	require.Equal(t, "s3", kind)
	i.S3 = store.(*recstore.S3)
	return i
}

func staticKeys(endpoint string) config.RecordingsS3 {
	return config.RecordingsS3{Endpoint: endpoint, Bucket: fakes3.Bucket, Region: "us-east-1", AccessKey: "ak", SecretKey: "sk"}
}

// unusual are the lines of the metric of unusual answers, without its name.
func unusual(t *testing.T, reg *metrics.Registry) []string {
	t.Helper()
	return seriesOf(t, reg, "werbot_recording_store_unusual_answers_total")
}

// seriesOf are the lines of the metric name, without the name.
func seriesOf(t *testing.T, reg *metrics.Registry, name string) (series []string) {
	t.Helper()
	w := httptest.NewRecorder()
	reg.Handler().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", nil))
	for line := range strings.Lines(w.Body.String()) {
		if rest, ok := strings.CutPrefix(line, name); ok {
			series = append(series, strings.TrimSpace(rest))
		}
	}
	return series
}

const unusualLine = "the recordings storage answered without the marks of S3"

// withoutETag answers each request as a proxy does that has a page for everything.
func withoutETag(w http.ResponseWriter, _ *http.Request) bool {
	w.Header().Set("Content-Type", "text/html")
	w.Header().Set("X-Amz-Version-Id", "v1")
	_, _ = io.WriteString(w, page)
	return true
}

// TestInstallationStoreWarnsWithoutETag: a success without an ETag is counted and logged,
// once a minute for each operation, and stays a success.
func TestInstallationStoreWarnsWithoutETag(t *testing.T) {
	f := fakes3.New(t)
	s := openInstallation(t, staticKeys(f.URL))
	org, sess := uuid.New(), uuid.New()
	f.Intercept = withoutETag
	for n, want := range []string{`{operation="PutObject"} 1`, `{operation="PutObject"} 2`} {
		assert.Equal(t, "v1", put(t, s, org, sess, n, "x"))
		assert.Contains(t, unusual(t, s.reg), want)
	}
	assert.Equal(t, 1, strings.Count(s.logs.String(), unusualLine), s.logs.String())
	assert.Contains(t, s.logs.String(), "level=WARN")
	assert.Contains(t, s.logs.String(), "operation=PutObject status=200 content_type=text/html")

	assert.Equal(t, page, read(t, s, org, sess, 0), "the body is left to its reader")
	assert.Equal(t, 2, strings.Count(s.logs.String(), unusualLine), "another operation")
	assert.ElementsMatch(t, []string{`{operation="GetObject"} 1`, `{operation="PutObject"} 2`, `{operation="UploadPart"} 0`}, unusual(t, s.reg))
	assert.Len(t, f.Lines(), 3, "nothing is tried again")
}

var ids = regexp.MustCompile(`[0-9a-f-]{36}`)

// TestInstallationStoreSameOutcome: a request ends as it does without the watch, whatever
// the bucket answers.
func TestInstallationStoreSameOutcome(t *testing.T) {
	for name, answer := range map[string]func(http.ResponseWriter, *http.Request) bool{
		"page":  withoutETag,
		"empty": func(http.ResponseWriter, *http.Request) bool { return true },
		"part": func(w http.ResponseWriter, r *http.Request) bool {
			return r.URL.Query().Has("partNumber") && withoutETag(w, r)
		},
		"refusal": func(w http.ResponseWriter, _ *http.Request) bool {
			fakes3.Error(w, http.StatusForbidden, "AccessDenied")
			return true
		},
	} {
		t.Run(name, func(t *testing.T) {
			plain, watched := fakes3.New(t), fakes3.New(t)
			plain.Intercept, watched.Intercept = answer, answer
			installed := openInstallation(t, staticKeys(watched.URL))
			outcomes := func(s *recstore.S3) (out []string) {
				recstore.SetParts(s, 5<<20, 2)
				calls := bucketCalls(t, s)
				calls["UploadPart"] = func() error {
					_, err := s.PutObject(t.Context(), uuid.NewString(), strings.NewReader(strings.Repeat("x", 6<<20)))
					return err
				}
				for _, operation := range []string{"PutObject", "GetObject", "UploadPart", "PutObjectLegalHold"} {
					out = append(out, ids.ReplaceAllString(fmt.Sprintf("%s: %v", operation, calls[operation]()), "id"))
				}
				return out
			}
			assert.Equal(t, outcomes(bucketAt(t, plain.URL, nil, io.Discard)), outcomes(installed.S3))
			if name == "part" {
				assert.Contains(t, unusual(t, installed.reg), `{operation="UploadPart"} 2`)
			}
		})
	}
}

// TestInstallationStoreQuietWithETag: the answers of S3 are not counted, and neither is a
// failure, which has no ETag in S3 either.
func TestInstallationStoreQuietWithETag(t *testing.T) {
	f := fakes3.New(t)
	f.LockXML = "<ObjectLockConfiguration><ObjectLockEnabled>Enabled</ObjectLockEnabled></ObjectLockConfiguration>"
	s := openInstallation(t, staticKeys(f.URL))
	org, _ := runSuite(t, s) // with chunks that are missing, a 404
	checkDelete(t, s)
	useBucket(t, s.S3)
	f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusInternalServerError)
		return true
	}
	_, err := s.Put(t.Context(), org, uuid.New(), 0, []byte("x"))
	require.Error(t, err)
	assert.ElementsMatch(t, []string{`{operation="GetObject"} 0`, `{operation="PutObject"} 0`, `{operation="UploadPart"} 0`}, unusual(t, s.reg))
	assert.NotContains(t, s.logs.String(), unusualLine)
}

// TestInstallationClientKeepsCredentialChain: with the credentials of the environment the
// client of the SDK is the one that is watched, with the limits it has without that.
func TestInstallationClientKeepsCredentialChain(t *testing.T) {
	emptyAWSConfig(t)
	f := fakes3.New(t)
	cfg := config.RecordingsS3{Endpoint: f.URL, Bucket: fakes3.Bucket, Region: "us-east-1"}
	s := openInstallation(t, cfg)
	runSuite(t, s)
	plain, err := recstore.NewS3(t.Context(), cfg, nil, nil)
	require.NoError(t, err)
	next, ok := recstore.Watched(recstore.HTTPClient(s.S3))
	require.True(t, ok)
	watched, sdk := next.(*awshttp.BuildableClient), recstore.HTTPClient(plain).(*awshttp.BuildableClient)
	assert.Equal(t, sdk.GetTimeout(), watched.GetTimeout())
	type limit struct {
		time.Duration
		set bool
	}
	limits := func(c *awshttp.BuildableClient) []any {
		read, set := c.GetReadTimeout()
		tr := c.GetTransport()
		return []any{limit{read, set}, tr.TLSHandshakeTimeout, tr.ResponseHeaderTimeout, tr.IdleConnTimeout, tr.ExpectContinueTimeout,
			tr.MaxIdleConnsPerHost, tr.MaxResponseHeaderBytes, tr.ForceAttemptHTTP2, tr.Proxy == nil, c.GetDialer().Timeout, c.GetDialer().KeepAlive}
	}
	assert.Equal(t, limits(sdk), limits(watched))
}

// answering gives the same answer to every request.
type answering struct{ header http.Header }

func (a answering) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Header: a.header, Body: http.NoBody, Request: r}, nil
}

// TestInstallationWarnsAgain: the log line comes back after a minute, while each answer
// is counted.
func TestInstallationWarnsAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs bytes.Buffer
		reg := metrics.NewRegistry()
		s, err := recstore.NewS3(t.Context(), staticKeys("http://bucket.example.test"), nil, nil,
			recstore.WatchedOver(&http.Client{Transport: answering{http.Header{}}}, reg, slog.New(slog.NewTextHandler(&logs, nil))))
		require.NoError(t, err)
		for _, lines := range []int{1, 1, 2, 2} {
			put(t, s, uuid.New(), uuid.New(), 0, "x")
			assert.Equal(t, lines, strings.Count(logs.String(), unusualLine))
			time.Sleep(30 * time.Second)
		}
		assert.Contains(t, unusual(t, reg), `{operation="PutObject"} 4`)
	})
}

// TestOwnStoreNotCounted: an own bucket still refuses such an answer. It is opened
// without the registry, so nothing counts it.
func TestOwnStoreNotCounted(t *testing.T) {
	f := fakes3.New(t)
	f.Intercept = withoutETag
	s := bucketAt(t, f.URL, &http.Client{}, io.Discard)
	_, err := s.Put(t.Context(), uuid.New(), uuid.New(), 0, []byte("x"))
	require.Error(t, err)
	assert.Equal(t, notS3, errorCodeOf(t, err))
	_, ok := recstore.Watched(recstore.HTTPClient(s))
	assert.False(t, ok)
}
