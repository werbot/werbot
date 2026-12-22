package recstore_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session/recstore"
)

// TestS3LockOwnBucketMultipart: SeaweedFS takes an object in parts from the client
// of an own bucket, with its marks and limits on each answer, and keeps no part of
// an upload that failed. An export of an organization is stored so.
func TestS3LockOwnBucketMultipart(t *testing.T) {
	ep := s3LockStand(t)
	_, raw, bucket := s3LockBucket(t, ep)
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint: ep, Bucket: bucket, Region: "us-east-1", AccessKey: s3LockAccessKey, SecretKey: s3LockSecretKey,
	}, &http.Client{}, nil)
	require.NoError(t, err)
	recstore.SetParts(s, 5<<20, 10)
	prefix := uuid.NewString() + "/exports/" + uuid.NewString() + "/"
	body := strings.Repeat("0123456789abcdef", 11<<16)
	putObject(t, s, prefix+"export.tar.gz", body)
	got, err := object(t, s, prefix+"export.tar.gz")
	require.NoError(t, err)
	assert.True(t, body == got)

	broken := errors.New("the archive failed")
	_, err = s.PutObject(t.Context(), prefix+"broken", io.MultiReader(strings.NewReader(body), iotest.ErrReader(broken)))
	require.ErrorIs(t, err, broken)
	uploads, err := raw.ListMultipartUploads(t.Context(), &s3.ListMultipartUploadsInput{Bucket: aws.String(bucket)})
	require.NoError(t, err)
	assert.Empty(t, uploads.Uploads)
	deleted, locked, err := s.DeletePrefix(t.Context(), prefix)
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
	assert.Zero(t, locked)
}
