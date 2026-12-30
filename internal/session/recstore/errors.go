package recstore

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"regexp"
	"syscall"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/werbot/werbot/internal/platform/safehttp"
)

// requestError is a failed bucket request as one code: the S3 code, or a fixed
// word for a transport failure. It shows nothing of the answer, the address or
// the credentials, so callers may show, log and store it.
type requestError struct {
	code string
	is   error // context.Canceled, DeadlineExceeded, ErrRefused, recordings.ErrSentOnce or ErrNotSent, for errors.Is
}

func (e *requestError) Error() string     { return e.code }
func (e *requestError) ErrorCode() string { return e.code }
func (e *requestError) Unwrap() error     { return e.is }

// codeOnly is err of a request of s as a requestError. The installation's bucket
// logs the whole cause here, the only place that has it: an operator needs the
// message of a refusal, and callers, jobs among them, get the code.
func (s *S3) codeOnly(err error) *requestError {
	e := &requestError{code: shownCode(err)}
	switch {
	case errors.Is(err, context.Canceled):
		e.is = context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		e.is = context.DeadlineExceeded
	}
	if s.log != nil && e.is != context.Canceled {
		s.log.Warn("recordings bucket request failed", "code", e.code, "err", err)
	}
	return e
}

// logRefusal logs a refusal of one object, which comes inside a 200 answer and
// so past codeOnly, for the installation's bucket. The error of the call names
// what was asked for; the key in the answer is text of the store.
func (s *S3) logRefusal(e types.Error) {
	if s.log != nil {
		s.log.Warn("recordings bucket refused a deletion", "code", plain(aws.ToString(e.Code)), "message", aws.ToString(e.Message))
	}
}

// plain is a code of an answer that may be shown.
func plain(code string) string {
	if plainCode.MatchString(code) {
		return code
	}
	return "unknown code"
}

// plainCode is what an S3 code looks like; the store sends the text.
var plainCode = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

func shownCode(err error) string {
	if code := errorCode(err); plainCode.MatchString(code) {
		return code
	}
	if word := transportWord(err); word != "" {
		return word
	}
	if status := httpStatus(err); status != 0 {
		return fmt.Sprintf("http %d", status)
	}
	return "request failed"
}

// transportWord names a failure to talk to the store, or is "".
func transportWord(err error) string {
	var dns *net.DNSError
	var timeout net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, safehttp.ErrAddressNotAllowed), errors.As(err, &dns):
		return "address not usable" // one word: the owner of a bucket learns no name and no address of the network
	case errors.Is(err, errNotS3):
		return "not an S3 answer"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case isTLS(err):
		return "tls"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	}
	return ""
}

func isTLS(err error) bool {
	var verify *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var op *net.OpError
	return errors.As(err, &verify) || errors.As(err, &record) || errors.As(err, &op) && op.Op == "remote error"
}

// errIdle is the cause of a GetObject stopped for a silent bucket.
var errIdle = fmt.Errorf("no byte for the idle time: %w", os.ErrDeadlineExceeded)

// stalled shows a failure of a request that errIdle ended as a timeout, so that
// it does not read as a caller that left.
func (s *S3) stalled(ctx context.Context, err error) error {
	if err == nil || err == io.EOF || context.Cause(ctx) != errIdle { //nolint:errorlint // a wrapped EOF is a failure
		return err
	}
	return fmt.Errorf("recstore: no byte from the bucket: %w", s.codeOnly(errIdle))
}
