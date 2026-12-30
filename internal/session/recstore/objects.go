package recstore

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // Content-MD5 header of S3 object PUTs
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/werbot/werbot/internal/session"
)

// Store is session.RecordingStore, for packages that do not import the session domain.
type Store = session.RecordingStore

// Bucket is a Store that also keeps other objects. The keys of the object
// methods are relative to the prefix; a Store key already carries it.
type Bucket interface {
	Store
	// WithPrefix is the bucket with prefix ("" or ending in "/") before every key.
	WithPrefix(prefix string) Bucket
	// PutObject streams r into key and returns its size; no object appears
	// unless r ends without an error.
	PutObject(ctx context.Context, key string, r io.Reader) (size int64, err error)
	// GetObject opens key; a missing object wraps fs.ErrNotExist.
	GetObject(ctx context.Context, key string) (io.ReadCloser, error)
	// DeleteObject removes key; a missing one is nil. A versioned bucket gets
	// a delete marker and keeps the versions: what must leave no version lives
	// under its own prefix and goes with DeletePrefix.
	DeleteObject(ctx context.Context, key string) error
	// The caller bounds DeleteObject with ctx.
	//
	// DeletePrefix removes every version and delete marker under prefix, which
	// ends in "/" and names an organization. locked counts the versions that
	// an Object Lock keeps. Every page is lasting progress: with an error, too,
	// deleted counts what is gone. ErrUnfinished says that ctx or the limit of
	// the call ended it and that the next call goes on; any other error is a
	// fault.
	DeletePrefix(ctx context.Context, prefix string) (deleted, locked int, err error)
}

var (
	_ Bucket = (*FS)(nil)
	_ Bucket = (*S3)(nil)
)

const (
	partSize     = 32 << 20
	maxParts     = 10000 // the limit of S3
	partTimeout  = 5 * time.Minute
	abortTimeout = 30 * time.Second
	idleTimeout  = time.Minute
)

// ErrTooLarge is an object with more parts than an upload may have.
var ErrTooLarge = errors.New("the object is too large")

// PutObject uploads r: one PUT when it fits in a part, a multipart upload else,
// which a failure aborts.
func (s *S3) PutObject(ctx context.Context, key string, r io.Reader) (int64, error) {
	full, err := objectKey(s.prefix, key)
	if err != nil {
		return 0, err
	}
	buf := make([]byte, s.partSize)
	n, err := fill(r, buf)
	switch {
	case err == nil:
		return s.multipart(ctx, full, buf, r)
	case err != io.EOF: //nolint:errorlint // a wrapped EOF is a failure of the source
		return 0, fmt.Errorf("recstore: object %s: %w", full, err)
	}
	ctx, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	if _, err := s.put(ctx, full, "application/octet-stream", buf[:n]); err != nil {
		return 0, err
	}
	return int64(n), nil
}

// fill reads r until p is full or r ends. Unlike io.ReadFull it keeps the error
// of r, so that a source cut short does not look like its end.
func fill(r io.Reader, p []byte) (n int, err error) {
	for n < len(p) && err == nil {
		var m int
		m, err = r.Read(p[n:])
		n += m
	}
	return n, err
}

// multipart uploads the full part in buf and the rest of r.
func (s *S3) multipart(ctx context.Context, key string, buf []byte, r io.Reader) (size int64, err error) {
	up, err := s.createUpload(ctx, key)
	if err != nil {
		return 0, fmt.Errorf("recstore: object %s: create upload: %w", key, s.codeOnly(err))
	}
	defer func() {
		if err == nil {
			return
		}
		if abortErr := s.abort(ctx, key, up.UploadId); abortErr != nil {
			err = fmt.Errorf("%w; abort upload: %w", err, abortErr)
		}
	}()
	parts, size, err := s.uploadParts(ctx, key, up.UploadId, buf, r)
	if err != nil {
		return 0, fmt.Errorf("recstore: object %s: %w", key, err)
	}
	ctx, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	_, err = s.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: up.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if err != nil {
		return 0, fmt.Errorf("recstore: object %s: complete upload: %w", key, s.codeOnly(err))
	}
	return size, nil
}

func (s *S3) createUpload(ctx context.Context, key string) (*s3.CreateMultipartUploadOutput, error) {
	ctx, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	return s.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), ContentType: aws.String("application/octet-stream"),
	})
}

func (s *S3) uploadParts(ctx context.Context, key string, id *string, buf []byte, r io.Reader) (parts []types.CompletedPart, size int64, err error) {
	var end error
	for n := len(buf); n > 0; {
		if len(parts) == s.maxParts {
			return nil, 0, fmt.Errorf("%w: it needs more than %d parts", ErrTooLarge, s.maxParts)
		}
		part, err := s.uploadPart(ctx, key, id, int32(len(parts)+1), buf[:n]) //nolint:gosec // at most maxParts
		if err != nil {
			return nil, 0, err
		}
		parts, size = append(parts, part), size+int64(n)
		if end != nil {
			break
		}
		n, end = fill(r, buf)
		if end != nil && end != io.EOF { //nolint:errorlint // see PutObject
			return nil, 0, end
		}
	}
	return parts, size, nil
}

func (s *S3) uploadPart(ctx context.Context, key string, id *string, number int32, body []byte) (types.CompletedPart, error) {
	ctx, cancel := context.WithTimeout(ctx, partTimeout)
	defer cancel()
	sum := md5.Sum(body) //nolint:gosec // Content-MD5 is the S3 integrity header, not a security hash
	out, err := s.client.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: id, PartNumber: aws.Int32(number),
		Body: bytes.NewReader(body), ContentLength: aws.Int64(int64(len(body))),
		ContentMD5: aws.String(base64.StdEncoding.EncodeToString(sum[:])),
	})
	if err != nil {
		return types.CompletedPart{}, fmt.Errorf("upload part %d: %w", number, s.codeOnly(err))
	}
	return types.CompletedPart{ETag: out.ETag, PartNumber: aws.Int32(number)}, nil
}

// abort drops the parts of a failed upload, also when ctx is already over. The
// parts of a failed abort are left to the AbortIncompleteMultipartUpload
// lifecycle rule of the bucket.
func (s *S3) abort(ctx context.Context, key string, id *string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abortTimeout)
	defer cancel()
	if _, err := s.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: aws.String(s.bucket), Key: aws.String(key), UploadId: id}); err != nil {
		return s.codeOnly(err)
	}
	return nil
}

// GetObject downloads key. There is no total limit: the reader fails when the
// bucket sends no byte for the idle time.
func (s *S3) GetObject(ctx context.Context, key string) (io.ReadCloser, error) {
	full, err := objectKey(s.prefix, key)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	timer := time.AfterFunc(s.idle, func() { cancel(errIdle) })
	rc, err := s.get(ctx, full, "")
	timer.Stop()
	if err != nil {
		err = s.stalled(ctx, err)
		cancel(nil)
		return nil, err
	}
	return &idleBody{ReadCloser: rc, s: s, ctx: ctx, cancel: cancel, timer: timer}, nil
}

// idleBody cancels its request when one Read waits longer than idle.
type idleBody struct {
	io.ReadCloser
	s      *S3
	ctx    context.Context //nolint:containedctx // of the request whose body this is
	cancel context.CancelCauseFunc
	timer  *time.Timer
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.s.idle)
	defer b.timer.Stop()
	n, err := b.ReadCloser.Read(p)
	return n, b.s.stalled(b.ctx, err)
}

func (b *idleBody) Close() error {
	defer b.cancel(nil)
	return b.ReadCloser.Close()
}

// DeleteObject deletes key.
func (s *S3) DeleteObject(ctx context.Context, key string) error {
	full, err := objectKey(s.prefix, key)
	if err != nil {
		return err
	}
	if _, err = s.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(full)}); err != nil {
		return fmt.Errorf("recstore: object %s: delete: %w", full, s.codeOnly(err))
	}
	return nil
}
