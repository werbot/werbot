package recstore

import (
	"log/slog"
	"net/http"
	"sync"
	"time"

	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// installClient is the HTTP client of the installation's bucket. A success that lacks
// the ETag of S3, such as the page of a proxy, passes for a stored object, but to refuse
// it could stop the recordings of an unusual server that works. So it is only counted and
// logged. What the marks have in the body is not looked at: the body is left to its reader.
// Failures of the bucket are counted too; what fails logs them (codeOnly).
type installClient struct {
	s3.HTTPClient
	log     *slog.Logger
	watched map[string]*watchedOperation // by name
}

type watchedOperation struct {
	unusual *metrics.Counter // nil: S3 sends no ETag header with it
	failed  *metrics.Counter

	mu     sync.Mutex
	warned time.Time
}

// warnEvery is the shortest time between two log lines about one operation.
const warnEvery = time.Minute

// patience is how long a request waits before its end counts as no answer of the bucket,
// whoever ends it: a gateway gives up a chunk after 10 seconds, and its cancel can come
// before the limit it sent. What ends sooner says nothing about the bucket: the caller has
// gone, or it brought a limit that is too short.
const patience = 5 * time.Second

// watchedOperations are those that move an object to or from the bucket.
var watchedOperations = []string{"PutObject", "GetObject", "CreateMultipartUpload", "UploadPart", "CompleteMultipartUpload"}

// watchAnswers puts an installClient over the HTTP client of a store.
func watchAnswers(reg *metrics.Registry, logger *slog.Logger) func(*s3.Options) {
	return func(o *s3.Options) {
		c := &installClient{HTTPClient: o.HTTPClient, log: logger, watched: map[string]*watchedOperation{}}
		for _, operation := range watchedOperations {
			w := &watchedOperation{failed: reg.Counter("werbot_recording_store_failures_total",
				"Requests to the recordings bucket of the installation without an answer or with a status of 500 or more, by operation. "+
					"Each attempt counts, also when the next one succeeds.", "operation", operation)}
			if marks[operation].etag {
				w.unusual = reg.Counter("werbot_recording_store_unusual_answers_total",
					"Successful answers of the recordings bucket of the installation without an ETag, by operation.", "operation", operation)
			}
			c.watched[operation] = w
		}
		o.HTTPClient = c
	}
}

// Do returns the answer as it is. The client of the SDK calls it for each attempt.
func (c *installClient) Do(r *http.Request) (*http.Response, error) {
	start := time.Now()
	res, err := c.HTTPClient.Do(r)
	operation := awsmiddleware.GetOperationName(r.Context())
	o := c.watched[operation]
	switch {
	case o == nil:
	case err != nil:
		if r.Context().Err() == nil || time.Since(start) >= patience {
			o.failed.Inc()
		}
	case res.StatusCode >= http.StatusInternalServerError:
		o.failed.Inc()
	case o.unusual != nil && res.StatusCode/100 == 2 && res.Header.Get("ETag") == "":
		o.unusual.Inc()
		if o.warn() {
			c.log.WarnContext(r.Context(), "the recordings storage answered without the marks of S3",
				"operation", operation, "status", res.StatusCode, "content_type", res.Header.Get("Content-Type"))
		}
	}
	return res, err
}

// warn reports whether a log line is due, and counts it as written.
func (o *watchedOperation) warn() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.warned.IsZero() && time.Since(o.warned) < warnEvery {
		return false
	}
	o.warned = time.Now()
	return true
}
