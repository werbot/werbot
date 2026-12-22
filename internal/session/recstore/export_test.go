package recstore

import "time"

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
