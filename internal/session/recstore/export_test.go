package recstore

import (
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/werbot/werbot/internal/platform/metrics"
)

// SetEndpointName makes s check ep as its configured endpoint while its
// requests still go to the client's endpoint (a loopback fake), so a test of
// a host rule never reaches the named host.
func SetEndpointName(s *S3, ep string) { s.endpoint = ep }

// SetParts sets the size and the most parts of a multipart upload of s.
func SetParts(s *S3, size, most int) { s.partSize, s.maxParts = size, most }

// SetIdle sets how long GetObject of s waits for the next byte.
func SetIdle(s *S3, d time.Duration) { s.idle = d }

// SetDeleteLimits sets the limits of one request of DeletePrefix and of the
// whole call.
func SetDeleteLimits(s *S3, request, whole time.Duration) {
	s.requestLimit, s.deleteLimit = request, whole
}

// HTTPClient is the client that s sends its requests with.
func HTTPClient(s *S3) s3.HTTPClient { return s.client.Options().HTTPClient }

// Watched is the client under one that watches the answers of the installation's bucket.
func Watched(c s3.HTTPClient) (s3.HTTPClient, bool) {
	w, ok := c.(*installClient)
	if !ok {
		return nil, false
	}
	return w.HTTPClient, true
}

// WatchedOver makes the client of a store watch the answers that next gets.
func WatchedOver(next s3.HTTPClient, reg *metrics.Registry, logger *slog.Logger) func(*s3.Options) {
	return func(o *s3.Options) {
		o.HTTPClient = next
		watchAnswers(reg, logger)(o)
	}
}
