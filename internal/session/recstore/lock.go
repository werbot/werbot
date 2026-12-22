package recstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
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
	})
	if err != nil {
		return fmt.Errorf("recstore: retain %s: %w", o.Key, s.codeOnly(err))
	}
	return nil
}

// LegalHold turns the legal hold of the object version on or off.
func (s *S3) LegalHold(ctx context.Context, o recordings.Object, on bool) error {
	status := types.ObjectLockLegalHoldStatusOff
	if on {
		status = types.ObjectLockLegalHoldStatusOn
	}
	_, err := s.client.PutObjectLegalHold(ctx, &s3.PutObjectLegalHoldInput{
		Bucket:    aws.String(s.bucket),
		Key:       aws.String(o.Key),
		VersionId: versionID(o.Version),
		LegalHold: &types.ObjectLockLegalHold{Status: status},
	})
	if err != nil {
		return fmt.Errorf("recstore: legal hold %s: %w", o.Key, s.codeOnly(err))
	}
	return nil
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
