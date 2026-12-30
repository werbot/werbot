package recstore

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // Content-MD5 header of S3 object PUTs
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// deleteBatch is the most keys of one DeleteObjects request.
const deleteBatch = 1000

// S3 stores chunks in an S3-compatible bucket.
type S3 struct {
	client   *s3.Client
	bucket   string
	endpoint string
	prefix   string
	log      *slog.Logger // of the installation's bucket; nil for one with its own HTTP client

	partSize, maxParts int           // of a multipart upload
	idle               time.Duration // longest wait for the next byte of GetObject

	requestLimit, deleteLimit time.Duration // of one request of DeletePrefix and of the whole call
}

// triedOnce ends the attempts at an address that safehttp refuses, and at an
// answer that ownClient refuses: the next one fails too, and the pauses between
// them would use up the time of the caller, who would read a timeout. A name that
// does not resolve is tried once too, also when the resolver only failed: more
// attempts would tell it from a refused address by the time they take.
var triedOnce = retry.IsErrorRetryableFunc(func(err error) aws.Ternary {
	_, long := errors.AsType[*http.MaxBytesError](err)
	if _, dns := errors.AsType[*net.DNSError](err); long || dns || errors.Is(err, errNotS3) || errors.Is(err, safehttp.ErrAddressNotAllowed) {
		return aws.FalseTernary
	}
	return aws.UnknownTernary
})

// NewS3 builds the client: static keys when AccessKey is set, else the default
// AWS credential chain. hc, when not nil, is the HTTP client of a bucket that is
// not the operator's; it needs static keys, so the credentials of the server
// never sign a request to another party. logger gets the cause of a failed
// request of the operator's bucket, never of one with hc. opts are the last to change
// the options of the client, when it has its HTTP client.
func NewS3(ctx context.Context, cfg config.RecordingsS3, hc *http.Client, logger *slog.Logger, opts ...func(*s3.Options)) (*S3, error) {
	if hc != nil && cfg.AccessKey == "" {
		return nil, errors.New("recstore: a bucket with its own HTTP client needs static keys")
	}
	apply := func(o *s3.Options) {
		o.Region = cfg.Region
		if hc != nil {
			o.HTTPClient = newOwnClient(hc)
			o.Retryer = retry.NewStandard(func(o *retry.StandardOptions) {
				o.Retryables = append([]retry.IsErrorRetryable{triedOnce}, o.Retryables...)
			})
		}
		if cfg.Endpoint != "" {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
			o.UsePathStyle = true
		}
		// S3-compatible servers often reject aws-chunked checksum trailers.
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	}
	var client *s3.Client
	if cfg.AccessKey != "" {
		static := s3.Options{Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")}
		apply(&static)
		client = s3.New(static, opts...)
	} else {
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Region))
		if err != nil {
			return nil, fmt.Errorf("load aws config: %w", err)
		}
		client = s3.NewFromConfig(awsCfg, append([]func(*s3.Options){apply}, opts...)...)
	}
	if hc != nil {
		logger = nil // the other party writes the cause, and it names the customer's endpoint
	}
	return &S3{
		client: client, bucket: cfg.Bucket, endpoint: cfg.Endpoint, log: logger,
		partSize: partSize, maxParts: maxParts, idle: idleTimeout,
		requestLimit: requestLimit, deleteLimit: deleteLimit,
	}, nil
}

// Key is the object key of chunk seq under the prefix of the store.
func (s *S3) Key(orgID, sessionID uuid.UUID, seq int) string {
	return s.prefix + session.ChunkKey(orgID, sessionID, seq)
}

// ManifestKey is the object key of the manifest under the prefix of the store.
func (s *S3) ManifestKey(orgID, sessionID uuid.UUID) string {
	return s.prefix + session.ManifestKey(orgID, sessionID)
}

// WithPrefix is the store with prefix put before every key.
func (s *S3) WithPrefix(prefix string) Bucket {
	c := *s
	c.prefix += prefix
	return &c
}

// Put uploads the chunk and returns its version ("" on an unversioned bucket).
func (s *S3) Put(ctx context.Context, orgID, sessionID uuid.UUID, seq int, gz []byte) (string, error) {
	if err := checkKey(orgID, sessionID, seq); err != nil {
		return "", err
	}
	return s.put(ctx, s.Key(orgID, sessionID, seq), "application/gzip", gz)
}

// PutManifest uploads manifest.json of the session and returns its version.
func (s *S3) PutManifest(ctx context.Context, orgID, sessionID uuid.UUID, body []byte) (string, error) {
	if err := checkKey(orgID, sessionID, 0); err != nil {
		return "", err
	}
	return s.put(ctx, s.ManifestKey(orgID, sessionID), "application/json", body)
}

// put always sends Content-MD5: buckets with a default retention require a
// checksum on every object PUT.
func (s *S3) put(ctx context.Context, key, contentType string, body []byte) (string, error) {
	sum := md5.Sum(body) //nolint:gosec // Content-MD5 is the S3 integrity header, not a security hash
	out, err := s.client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:        aws.String(s.bucket),
		Key:           aws.String(key),
		Body:          bytes.NewReader(body),
		ContentLength: aws.Int64(int64(len(body))),
		ContentType:   aws.String(contentType),
		ContentMD5:    aws.String(base64.StdEncoding.EncodeToString(sum[:])),
	})
	if err != nil {
		return "", fmt.Errorf("recording object %s: put: %w", key, s.codeOnly(err))
	}
	return aws.ToString(out.VersionId), nil
}

// Get downloads the chunk at version ("" reads the latest); a missing object
// or version wraps fs.ErrNotExist.
func (s *S3) Get(ctx context.Context, orgID, sessionID uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	if err := checkKey(orgID, sessionID, seq); err != nil {
		return nil, err
	}
	return s.get(ctx, s.Key(orgID, sessionID, seq), version)
}

func (s *S3) get(ctx context.Context, key, version string) (io.ReadCloser, error) {
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key), VersionId: s.versionID(version)})
	if err != nil {
		var nsk *types.NoSuchKey
		if errors.As(err, &nsk) || errorCode(err) == "NoSuchVersion" {
			return nil, fmt.Errorf("recording chunk %s: %w", key, fs.ErrNotExist)
		}
		return nil, fmt.Errorf("recording chunk %s: get: %w", key, s.codeOnly(err))
	}
	return &body{ReadCloser: out.Body, s: s, key: key}, nil
}

// ErrRefused, ErrChunkDamaged and ErrChain are those of session, for packages
// that do not import the session domain.
var (
	ErrRefused      = session.ErrRefused
	ErrChunkDamaged = session.ErrChunkDamaged
	ErrChain        = session.ErrChain
)

// refusal is the error of an object the store did not delete, with its code. A
// key that was not asked for is text of the answer and is not shown.
func refusal(asked []recordings.Object, key, code string) error {
	err := &requestError{code: code, is: ErrRefused}
	if !slices.ContainsFunc(asked, func(o recordings.Object) bool { return o.Key == key }) {
		return fmt.Errorf("recstore: delete: %w", err)
	}
	return fmt.Errorf("recstore: delete %s: %w", key, err)
}

// body is the body of a download: an error while it is read carries a code
// only, too.
type body struct {
	io.ReadCloser
	s   *S3
	key string
}

func (b *body) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF { //nolint:errorlint // a wrapped EOF is a failure
		err = fmt.Errorf("recording object %s: read: %w", b.key, b.s.codeOnly(err))
	}
	return n, err
}

// Delete removes the objects in DeleteObjects requests of up to 1000: exact
// versions where Version is set, by key otherwise. Objects under retention or
// legal hold stay; the first refused one is returned as the error. An object
// outside <org>/<session>/ refuses the whole call before any request.
func (s *S3) Delete(ctx context.Context, orgID, sessionID uuid.UUID, objects []recordings.Object) error {
	if err := checkKey(orgID, sessionID, 0); err != nil {
		return err
	}
	prefix := strings.TrimSuffix(s.ManifestKey(orgID, sessionID), "manifest.json")
	ids := make([]types.ObjectIdentifier, len(objects))
	for i, o := range objects {
		if !strings.HasPrefix(o.Key, prefix) {
			return fmt.Errorf("recstore: delete %s: not an object of recording %s", o.Key, prefix)
		}
		ids[i] = types.ObjectIdentifier{Key: aws.String(o.Key), VersionId: s.versionID(o.Version)}
	}
	var errs error
	for batch := range slices.Chunk(ids, deleteBatch) {
		out, err := s.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(s.bucket),
			Delete: &types.Delete{Objects: batch, Quiet: aws.Bool(true)},
		})
		if err != nil {
			return fmt.Errorf("recording %s/%s: delete: %w", orgID, sessionID, s.codeOnly(err))
		}
		if len(out.Errors) > 0 && errs == nil {
			e := out.Errors[0]
			s.logRefusal(e)
			errs = refusal(objects, aws.ToString(e.Key), plain(aws.ToString(e.Code)))
		}
	}
	return errs
}
