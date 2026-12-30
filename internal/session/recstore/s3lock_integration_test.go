package recstore_test

import (
	"fmt"
	"io/fs"
	"net"
	"net/http"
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
	"golang.org/x/sync/errgroup"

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
	}, nil, nil)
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

// TestS3LockOwnBucket: SeaweedFS gives every answer the mark that the client of an
// own bucket asks for.
func TestS3LockOwnBucket(t *testing.T) {
	ep := s3LockStand(t)
	_, _, bucket := s3LockBucket(t, ep)
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint: ep, Bucket: bucket, Region: "us-east-1", AccessKey: s3LockAccessKey, SecretKey: s3LockSecretKey,
	}, &http.Client{}, nil)
	require.NoError(t, err)
	useBucket(t, s)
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

// TestS3ObjectLockDeletePrefix: DeletePrefix on SeaweedFS removes every version
// and delete marker of one organization and counts a locked version.
func TestS3ObjectLockDeletePrefix(t *testing.T) {
	ep := s3LockStand(t)
	s, _, _ := s3LockBucket(t, ep)
	ctx := t.Context()
	org, other := uuid.New(), uuid.New()
	prefix := org.String() + "/"
	putObject(t, s, prefix+"a", "1")
	putObject(t, s, prefix+"a", "2")
	require.NoError(t, s.DeleteObject(ctx, prefix+"a"))
	putObject(t, s, other.String()+"/a", "b")
	locked := recordings.Object{Key: prefix + "locked"}
	putObject(t, s, locked.Key, "l")
	require.NoError(t, s.Retain(ctx, locked, recordings.ModeCompliance, time.Now().Add(s3LockCompliance)))

	deleted, kept, err := s.DeletePrefix(ctx, prefix)
	require.NoError(t, err)
	assert.Equal(t, 3, deleted)
	assert.Equal(t, 1, kept)
	got, err := object(t, s, other.String()+"/a")
	require.NoError(t, err)
	assert.Equal(t, "b", got)
}

// TestS3ObjectLockMultipart: SeaweedFS takes parts with Content-MD5 into an
// Object Lock bucket.
func TestS3ObjectLockMultipart(t *testing.T) {
	ep := s3LockStand(t)
	s, _, _ := s3LockBucket(t, ep)
	recstore.SetParts(s, 5<<20, 10)
	body := strings.Repeat("0123456789abcdef", 11<<16)
	putObject(t, s, "big", body)
	got, err := object(t, s, "big")
	require.NoError(t, err)
	assert.Equal(t, len(body), len(got))
}

// s3PlainBucket is a store on a new bucket of the stand without versions.
func s3PlainBucket(t *testing.T, ep string) *recstore.S3 {
	t.Helper()
	_, raw, _ := s3LockBucket(t, ep)
	bucket := "werbot-plain-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	_, err := raw.CreateBucket(t.Context(), &s3.CreateBucketInput{Bucket: aws.String(bucket)})
	require.NoError(t, err)
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint: ep, Bucket: bucket, Region: "us-east-1", AccessKey: s3LockAccessKey, SecretKey: s3LockSecretKey,
	}, nil, nil)
	require.NoError(t, err)
	return s
}

// TestS3LockDeletePrefixUnversioned: DeletePrefix works on a bucket of
// SeaweedFS without versions, the usual recordings bucket.
func TestS3LockDeletePrefixUnversioned(t *testing.T) {
	ep := s3LockStand(t)
	s := s3PlainBucket(t, ep)
	org, other := uuid.New(), uuid.New()
	putObject(t, s, org.String()+"/a", "1")
	putObject(t, s, org.String()+"/b", "2")
	putObject(t, s, other.String()+"/a", "3")
	deleted, locked, err := s.DeletePrefix(t.Context(), org.String()+"/")
	require.NoError(t, err)
	assert.Equal(t, 2, deleted)
	assert.Zero(t, locked)
	_, err = object(t, s, org.String()+"/a")
	require.ErrorIs(t, err, fs.ErrNotExist)
	got, err := object(t, s, other.String()+"/a")
	require.NoError(t, err)
	assert.Equal(t, "3", got)
}

// TestS3LockDeletePrefixPages: more than one page of 1000 on SeaweedFS, on a
// bucket without versions and behind a page of locked versions, which only the
// markers of the store lead past.
func TestS3LockDeletePrefixPages(t *testing.T) {
	const n = 1050
	ep := s3LockStand(t)
	versioned, _, _ := s3LockBucket(t, ep)
	for name, c := range map[string]struct {
		s      *recstore.S3
		locked int
	}{"plain": {s3PlainBucket(t, ep), 0}, "locked first page": {versioned, n}} {
		t.Run(name, func(t *testing.T) {
			recstore.SetParts(c.s, 1<<10, 1) // small buffers for the parallel uploads
			prefix, other := uuid.NewString()+"/", uuid.NewString()+"/"
			uploads, ctx := errgroup.WithContext(t.Context())
			uploads.SetLimit(32)
			upload := func(key string, lock bool) {
				uploads.Go(func() error {
					_, err := c.s.PutObject(ctx, key, strings.NewReader("x"))
					if err == nil && lock {
						err = c.s.Retain(ctx, recordings.Object{Key: key}, recordings.ModeGovernance, time.Now().Add(10*time.Minute))
					}
					return err
				})
			}
			for i := range c.locked {
				upload(fmt.Sprintf("%sa%04d", prefix, i), true)
			}
			for i := range n {
				upload(fmt.Sprintf("%sb%04d", prefix, i), false)
			}
			upload(other+"b", false)
			require.NoError(t, uploads.Wait())

			start := time.Now()
			deleted, locked, err := c.s.DeletePrefix(t.Context(), prefix)
			t.Logf("%d deleted, %d locked in %s", deleted, locked, time.Since(start))
			require.NoError(t, err)
			assert.Equal(t, n, deleted)
			assert.Equal(t, c.locked, locked)
			_, err = object(t, c.s, fmt.Sprintf("%sb%04d", prefix, n-1))
			require.ErrorIs(t, err, fs.ErrNotExist)
			_, err = object(t, c.s, other+"b")
			require.NoError(t, err)
		})
	}
}
