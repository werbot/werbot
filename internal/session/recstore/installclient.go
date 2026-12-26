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
type installClient struct {
	s3.HTTPClient
	log     *slog.Logger
	unusual map[string]*unusualAnswers // by operation
}

type unusualAnswers struct {
	count *metrics.Counter

	mu     sync.Mutex
	warned time.Time
}

// warnEvery is the shortest time between two log lines about one operation.
const warnEvery = time.Minute

// watchAnswers puts an installClient over the HTTP client of a store.
func watchAnswers(reg *metrics.Registry, logger *slog.Logger) func(*s3.Options) {
	return func(o *s3.Options) {
		c := &installClient{HTTPClient: o.HTTPClient, log: logger, unusual: map[string]*unusualAnswers{}}
		for operation, m := range marks {
			if m.etag {
				c.unusual[operation] = &unusualAnswers{count: reg.Counter("werbot_recording_store_unusual_answers_total",
					"Successful answers of the recordings bucket of the installation without an ETag, by operation.", "operation", operation)}
			}
		}
		o.HTTPClient = c
	}
}

// Do returns the answer as it is.
func (c *installClient) Do(r *http.Request) (*http.Response, error) {
	res, err := c.HTTPClient.Do(r)
	if err != nil || res.StatusCode/100 != 2 || res.Header.Get("ETag") != "" {
		return res, err
	}
	operation := awsmiddleware.GetOperationName(r.Context())
	if u := c.unusual[operation]; u != nil {
		u.count.Inc()
		if u.warn() {
			c.log.WarnContext(r.Context(), "the recordings storage answered without the marks of S3",
				"operation", operation, "status", res.StatusCode, "content_type", res.Header.Get("Content-Type"))
		}
	}
	return res, nil
}

// warn reports whether a log line is due, and counts it as written.
func (u *unusualAnswers) warn() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.warned.IsZero() && time.Since(u.warned) < warnEvery {
		return false
	}
	u.warned = time.Now()
	return true
}
