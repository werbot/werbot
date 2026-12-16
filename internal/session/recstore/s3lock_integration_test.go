package recstore_test

import (
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk/recordings"
)

// Credentials of the stand, fixed in deploy/e2e/s3lock.yaml.
const (
	s3LockAccessKey = "werbot"
	s3LockSecretKey = "werbot-s3lock-secret" //nolint:gosec // stand credential, not a secret
	// s3LockCompliance is the longest COMPLIANCE retention a test may set: it
	// cannot be shortened or removed, even on the stand.
	s3LockCompliance = 30 * time.Second
)

// s3LockEndpoint accepts only an http(s) URL whose host is a loopback IP
// literal: Object Lock retention is irreversible, so these tests never run
// against a real bucket.
func s3LockEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("WERBOT_TEST_S3LOCK: %w", err)
	}
	ip := net.ParseIP(u.Hostname())
	if (u.Scheme != "http" && u.Scheme != "https") || ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("WERBOT_TEST_S3LOCK %q: only a loopback stand (make test-s3lock) is allowed", raw)
	}
	return nil
}

func TestS3LockStandLoopbackOnly(t *testing.T) {
	for _, ok := range []string{"http://127.0.0.1:18333", "http://[::1]:18333", "https://127.0.0.2:443"} {
		assert.NoError(t, s3LockEndpoint(ok), ok)
	}
	for _, bad := range []string{"", "127.0.0.1:18333", "https://s3.amazonaws.com", "http://10.0.0.1:8333",
		"http://localhost:18333", "http://stand.example.test:18333", "http://127.0.0.1.example.test", "ftp://127.0.0.1"} {
		assert.Error(t, s3LockEndpoint(bad), bad)
	}
}

// s3LockBucket creates a bucket with Object Lock on the stand and returns a
// store on it plus the raw client for the setup calls.
func s3LockBucket(t *testing.T, ep string) (*recstore.S3, *s3.Client, string) {
	t.Helper()
	bucket := "werbot-lock-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	raw := s3.New(s3.Options{
		Region: "us-east-1", BaseEndpoint: aws.String(ep), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(s3LockAccessKey, s3LockSecretKey, ""),
	})
	_, err := raw.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(bucket), ObjectLockEnabledForBucket: aws.Bool(true)})
	require.NoError(t, err, "create bucket with object lock")
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint: ep, Bucket: bucket, Region: "us-east-1", AccessKey: s3LockAccessKey, SecretKey: s3LockSecretKey,
	})
	require.NoError(t, err)
	return s, raw, bucket
}

func s3LockStand(t *testing.T) string {
	t.Helper()
	ep := os.Getenv("WERBOT_TEST_S3LOCK")
	if ep == "" {
		t.Skip("WERBOT_TEST_S3LOCK not set (make test-s3lock)")
	}
	if err := s3LockEndpoint(ep); err != nil {
		t.Fatal(err)
	}
	return ep
}

// TestS3ObjectLockIntegration: on SeaweedFS with Object Lock, a COMPLIANCE
// version cannot be deleted and stays readable, a new Put adds a version
// without touching the pinned one, a legal hold blocks a delete until
// released and the retention expired.
func TestS3ObjectLockIntegration(t *testing.T) {
	ep := s3LockStand(t)
	s, _, _ := s3LockBucket(t, ep)
	ctx := t.Context()
	lc, err := s.LockConfig(ctx)
	require.NoError(t, err)
	assert.Equal(t, recordings.LockConfig{Enabled: true}, lc)

	org, sess := uuid.New(), uuid.New()
	v1 := put(t, s, org, sess, 0, "first")
	require.NotEmpty(t, v1)
	o1 := recordings.Object{Key: session.ChunkKey(org, sess, 0), Version: v1}
	require.NoError(t, s.Retain(ctx, o1, recordings.ModeCompliance, time.Now().Add(s3LockCompliance)))
	require.ErrorContains(t, s.Delete(ctx, org, sess, []recordings.Object{o1}), "recstore: delete "+o1.Key+": AccessDenied")
	got, err := readVersion(t, s, org, sess, 0, v1)
	require.NoError(t, err)
	assert.Equal(t, "first", got, "the locked version stays readable")

	v2 := put(t, s, org, sess, 0, "second")
	require.NotEqual(t, v1, v2)
	got, err = readVersion(t, s, org, sess, 0, v1)
	require.NoError(t, err)
	assert.Equal(t, "first", got, "the pinned version keeps its body")
	assert.Equal(t, "second", read(t, s, org, sess, 0))

	mv, err := s.PutManifest(ctx, org, sess, []byte(`{"version":1}`))
	require.NoError(t, err)
	assert.NotEmpty(t, mv)

	// legal hold on a short GOVERNANCE version: held → refused; released and expired → deleted
	o3 := recordings.Object{Key: session.ChunkKey(org, sess, 1), Version: put(t, s, org, sess, 1, "held")}
	until := time.Now().Add(3 * time.Second)
	require.NoError(t, s.Retain(ctx, o3, recordings.ModeGovernance, until))
	require.NoError(t, s.LegalHold(ctx, o3, true))
	require.Eventually(t, func() bool { return time.Now().After(until.Add(time.Second)) }, 10*time.Second, 100*time.Millisecond,
		"the retention expires, only the hold is left")
	require.ErrorContains(t, s.Delete(ctx, org, sess, []recordings.Object{o3}), "AccessDenied", "the legal hold keeps the version")
	require.NoError(t, s.LegalHold(ctx, o3, false))
	require.NoError(t, s.Delete(ctx, org, sess, []recordings.Object{o3}))
	_, err = readVersion(t, s, org, sess, 1, o3.Version)
	require.ErrorIs(t, err, fs.ErrNotExist)
}

// TestS3ObjectLockDefaultRetention: a bucket with a default GOVERNANCE
// retention reports it and accepts chunk and manifest PUTs (Content-MD5).
func TestS3ObjectLockDefaultRetention(t *testing.T) {
	ep := s3LockStand(t)
	s, raw, bucket := s3LockBucket(t, ep)
	_, err := raw.PutObjectLockConfiguration(t.Context(), &s3.PutObjectLockConfigurationInput{
		Bucket: aws.String(bucket),
		ObjectLockConfiguration: &types.ObjectLockConfiguration{
			ObjectLockEnabled: types.ObjectLockEnabledEnabled,
			Rule:              &types.ObjectLockRule{DefaultRetention: &types.DefaultRetention{Mode: types.ObjectLockRetentionModeGovernance, Days: aws.Int32(1)}},
		},
	})
	require.NoError(t, err)
	lc, err := s.LockConfig(t.Context())
	require.NoError(t, err)
	assert.Equal(t, recordings.LockConfig{Enabled: true, DefaultMode: recordings.ModeGovernance, DefaultRetention: 24 * time.Hour}, lc)

	org, sess := uuid.New(), uuid.New()
	assert.NotEmpty(t, put(t, s, org, sess, 0, "x"))
	v, err := s.PutManifest(t.Context(), org, sess, []byte(`{"version":1}`))
	require.NoError(t, err)
	assert.NotEmpty(t, v)
	err = s.Delete(t.Context(), org, sess, []recordings.Object{{Key: session.ManifestKey(org, sess), Version: v}})
	require.Error(t, err, "the default retention keeps the version")
	assert.NotErrorIs(t, err, recordings.ErrLockUnsupported)
}
