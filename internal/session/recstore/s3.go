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
	"path"
	"slices"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"

	"github.com/werbot/werbot/internal/platform/config"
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
}

// NewS3 builds the client: static keys when AccessKey is set, else the default AWS credential chain.
func NewS3(ctx context.Context, cfg config.RecordingsS3) (*S3, error) {
	apply := func(o *s3.Options) {
		o.Region = cfg.Region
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
		opts := s3.Options{Credentials: credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, "")}
		apply(&opts)
		client = s3.New(opts)
	} else {
		awsCfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(cfg.Region))
		if err != nil {
			return nil, fmt.Errorf("load aws config: %w", err)
		}
		client = s3.NewFromConfig(awsCfg, apply)
	}
	return &S3{client: client, bucket: cfg.Bucket, endpoint: cfg.Endpoint}, nil
}

// Put uploads the chunk and returns its version ("" on an unversioned bucket).
func (s *S3) Put(ctx context.Context, orgID, sessionID uuid.UUID, seq int, gz []byte) (string, error) {
	if err := checkKey(orgID, sessionID, seq); err != nil {
		return "", err
	}
	return s.put(ctx, session.ChunkKey(orgID, sessionID, seq), "application/gzip", gz)
}

// PutManifest uploads manifest.json of the session and returns its version.
func (s *S3) PutManifest(ctx context.Context, orgID, sessionID uuid.UUID, body []byte) (string, error) {
	if err := checkKey(orgID, sessionID, 0); err != nil {
		return "", err
	}
	return s.put(ctx, session.ManifestKey(orgID, sessionID), "application/json", body)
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
		return "", fmt.Errorf("recording object %s: %w", key, err)
	}
	return aws.ToString(out.VersionId), nil
}

// Get downloads the chunk at version ("" reads the latest); a missing object
// or version wraps fs.ErrNotExist.
func (s *S3) Get(ctx context.Context, orgID, sessionID uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	if err := checkKey(orgID, sessionID, seq); err != nil {
		return nil, err
	}
	key := session.ChunkKey(orgID, sessionID, seq)
	out, err := s.client.GetObject(ctx, &s3.GetObjectInput{Bucket: aws.String(s.bucket), Key: aws.String(key), VersionId: versionID(version)})
	if err != nil {
		var nsk *types.NoSuchKey
		if errors.As(err, &nsk) || errorCode(err) == "NoSuchVersion" {
			return nil, fmt.Errorf("recording chunk %s: %w", key, fs.ErrNotExist)
		}
		return nil, fmt.Errorf("recording chunk %s: %w", key, err)
	}
	return out.Body, nil
}

// Delete removes the objects in DeleteObjects requests of up to 1000: exact
// versions where Version is set, by key otherwise. Objects under retention or
// legal hold stay; the first refused one is returned as the error. An object
// outside <org>/<session>/ refuses the whole call before any request.
func (s *S3) Delete(ctx context.Context, orgID, sessionID uuid.UUID, objects []recordings.Object) error {
	if err := checkKey(orgID, sessionID, 0); err != nil {
		return err
	}
	prefix := path.Dir(session.ChunkKey(orgID, sessionID, 0)) + "/"
	ids := make([]types.ObjectIdentifier, len(objects))
	for i, o := range objects {
		if !strings.HasPrefix(o.Key, prefix) {
			return fmt.Errorf("recstore: delete %s: not an object of recording %s", o.Key, prefix)
		}
		ids[i] = types.ObjectIdentifier{Key: aws.String(o.Key), VersionId: versionID(o.Version)}
	}
	var errs error
	for batch := range slices.Chunk(ids, deleteBatch) {
		out, err := s.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(s.bucket),
			Delete: &types.Delete{Objects: batch, Quiet: aws.Bool(true)},
		})
		if err != nil {
			return fmt.Errorf("recording %s/%s: %w", orgID, sessionID, err)
		}
		if len(out.Errors) > 0 && errs == nil {
			e := out.Errors[0]
			errs = fmt.Errorf("recstore: delete %s: %s", aws.ToString(e.Key), aws.ToString(e.Code))
		}
	}
	return errs
}
