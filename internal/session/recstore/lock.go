package recstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/werbot/werbot/sdk/recordings"
)

// S3 Object Lock calls. BypassGovernanceRetention is never set: no request of
// this store shortens or removes a retention.

// LockConfig reads the Object Lock configuration of the bucket. Cloudflare R2
// is refused without a request; a bucket without a configuration is {Enabled: false}.
func (s *S3) LockConfig(ctx context.Context) (recordings.LockConfig, error) {
	if u, err := url.Parse(s.endpoint); err == nil && strings.HasSuffix(strings.ToLower(u.Hostname()), ".r2.cloudflarestorage.com") {
		return recordings.LockConfig{}, fmt.Errorf("%w: Cloudflare R2 does not support the S3 Object Lock API; use AWS S3 or SeaweedFS 3.94 or later", recordings.ErrLockUnsupported)
	}
	out, err := s.client.GetObjectLockConfiguration(ctx, &s3.GetObjectLockConfigurationInput{Bucket: aws.String(s.bucket)})
	switch {
	case errorCode(err) == "ObjectLockConfigurationNotFoundError":
		return recordings.LockConfig{}, nil
	case notImplemented(err):
		return recordings.LockConfig{}, fmt.Errorf("%w: the storage does not implement the S3 Object Lock API (SeaweedFS 3.94 or later is required)", recordings.ErrLockUnsupported)
	case err != nil:
		return recordings.LockConfig{}, fmt.Errorf("recordings bucket object lock: %w", s.codeOnly(err))
	}
	return lockConfig(out.ObjectLockConfiguration), nil
}

func lockConfig(c *types.ObjectLockConfiguration) recordings.LockConfig {
	if c == nil || c.ObjectLockEnabled != types.ObjectLockEnabledEnabled {
		return recordings.LockConfig{}
	}
	lc := recordings.LockConfig{Enabled: true}
	if c.Rule == nil || c.Rule.DefaultRetention == nil {
		return lc
	}
	d := c.Rule.DefaultRetention
	lc.DefaultMode = string(d.Mode)
	const day = 24 * time.Hour
	switch {
	case d.Days != nil:
		lc.DefaultRetention = time.Duration(*d.Days) * day
	case d.Years != nil:
		lc.DefaultRetention = time.Duration(*d.Years) * 365 * day
	}
	return lc
}

// Retain sets the retention of the object version until the given time.
func (s *S3) Retain(ctx context.Context, o recordings.Object, mode string, until time.Time) error {
	if mode != recordings.ModeGovernance && mode != recordings.ModeCompliance {
		return fmt.Errorf("recstore: retain %s: invalid mode %q", o.Key, mode)
	}
	_, err := s.client.PutObjectRetention(ctx, &s3.PutObjectRetentionInput{
		Bucket:    aws.String(s.bucket),
		Key:       aws.String(o.Key),
		VersionId: versionID(o.Version),
		Retention: &types.ObjectLockRetention{Mode: types.ObjectLockRetentionMode(mode), RetainUntilDate: aws.Time(until.UTC())},
	}, func(o *s3.Options) { o.HTTPClient = &sends{HTTPClient: o.HTTPClient} })
	if err != nil {
		return fmt.Errorf("recstore: retain %s: %w", o.Key, s.codeOnly(err))
	}
	return nil
}

// LegalHold turns the legal hold of the object version on or off. Off is sent once:
// when its answer is lost it can have worked, and by the time of a second request the
// legal hold can be somebody else's. When one request was sent and its answer proves that
// nothing changed, the error is recordings.ErrSentOnce. When no request got a connection, as
// while the storage restarts, it is recordings.ErrNotSent, unless the time of ctx or of the
// dialer was over.
func (s *S3) LegalHold(ctx context.Context, o recordings.Object, on bool) error {
	status, attempts := types.ObjectLockLegalHoldStatusOff, 1
	if on {
		status, attempts = types.ObjectLockLegalHoldStatusOn, 0 // 0: those of the client
	}
	sent := &sends{}
	_, err := s.client.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{
		Bucket:    aws.String(s.bucket),
		Key:       aws.String(o.Key),
		VersionId: versionID(o.Version),
		LegalHold: &types.ObjectLockLegalHold{Status: status},
	}, func(o *s3.Options) {
		sent.HTTPClient = o.HTTPClient
		o.RetryMaxAttempts, o.HTTPClient = attempts, sent
	})
	if err != nil {
		failed := s.codeOnly(err)
		switch {
		case failed.is != nil: // it was cut off or got no answer in time
		case !sent.connected.Load():
			failed.is = recordings.ErrNotSent
		case sent.n == 1 && changedNothing(err):
			failed.is = recordings.ErrSentOnce
		}
		return fmt.Errorf("recstore: legal hold %s: %w", o.Key, failed)
	}
	return nil
}

// changedNothing reports whether the answer in err proves that its request did not work: S3
// refused it, sent it elsewhere or asks to slow down. The page of a proxy with such a status
// proves it too, because the proxy did not pass the request on. A status from 500 and a 408
// prove nothing: the one who sent them can have given up waiting for a request that worked.
// Nor does a 200 with an error in it, to which the SDK gives the status 500.
func changedNothing(err error) bool {
	status, code := httpStatus(err), errorCode(err)
	if status == http.StatusServiceUnavailable {
		return code == "SlowDown" // only S3 says so
	}
	return status >= 300 && status < 500 && status != http.StatusRequestTimeout && code != "RequestTimeout"
}

// sends sends the requests of one call that sets a lock, and counts them with its
// repetitions. In the installation's bucket too, a success of such a call has the mark of
// its operation: the page of a proxy says nothing of the lock.
type sends struct {
	s3.HTTPClient
	n         int
	connected atomic.Bool // a request had a connection, so it can have reached the storage
}

func (c *sends) Do(r *http.Request) (*http.Response, error) {
	c.n++
	res, err := c.HTTPClient.Do(r.WithContext(httptrace.WithClientTrace(r.Context(),
		&httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { c.connected.Store(true) }})))
	if err != nil || res.StatusCode/100 != 2 {
		return res, err
	}
	return wholeAnswer(res, awsmiddleware.GetOperationName(r.Context()), maxAnswer)
}

// LegalHoldOf reports whether the object version has a legal hold.
func (s *S3) LegalHoldOf(ctx context.Context, o recordings.Object) (bool, error) {
	out, err := s.client.GetObjectLegalHold(ctx, &s3.GetObjectLegalHoldInput{
		Bucket:    aws.String(s.bucket),
		Key:       aws.String(o.Key),
		VersionId: versionID(o.Version),
	})
	switch errorCode(err) {
	// AWS, SeaweedFS and Ceph: it never had one. AWS and Ceph say InvalidRequest of a bucket without Object Lock.
	case "NoSuchObjectLockConfiguration", "NoSuchObjectLegalHold", "ObjectLockConfigurationNotFoundError":
		return false, nil
	}
	if err == nil && out.LegalHold != nil {
		switch out.LegalHold.Status {
		case types.ObjectLockLegalHoldStatusOn:
			return true, nil
		case types.ObjectLockLegalHoldStatusOff:
			return false, nil
		}
	}
	if err == nil {
		err = errNotS3
	}
	return false, fmt.Errorf("recstore: legal hold of %s: %w", o.Key, s.codeOnly(err))
}

// versionID is the VersionId of a request: nil addresses the latest version.
func versionID(v string) *string {
	if v == "" {
		return nil
	}
	return aws.String(v)
}

// notImplemented reports a store that does not know the operation.
func notImplemented(err error) bool {
	return errorCode(err) == "NotImplemented" || httpStatus(err) == http.StatusNotImplemented
}

// errorCode returns the S3 error code of err, or "".
func errorCode(err error) string {
	var e interface{ ErrorCode() string }
	if errors.As(err, &e) {
		return e.ErrorCode()
	}
	return ""
}

// httpStatus returns the HTTP status of a failed S3 response, or 0.
func httpStatus(err error) int {
	var e interface{ HTTPStatusCode() int }
	if errors.As(err, &e) {
		return e.HTTPStatusCode()
	}
	return 0
}
