package recstore_test

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// eachBucket runs f on the file system and on the fake S3.
func eachBucket(t *testing.T, f func(t *testing.T, b recstore.Bucket)) {
	t.Helper()
	t.Run("fs", func(t *testing.T) { f(t, recstore.NewFS(t.TempDir())) })
	t.Run("s3", func(t *testing.T) {
		s, _ := fakeStore(t)
		f(t, s)
	})
}

func object(t *testing.T, b recstore.Bucket, key string) (string, error) {
	t.Helper()
	rc, err := b.GetObject(t.Context(), key)
	if err != nil {
		return "", err
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	return string(body), err
}

func putObject(t *testing.T, b recstore.Bucket, key, body string) {
	t.Helper()
	n, err := b.PutObject(t.Context(), key, strings.NewReader(body))
	require.NoError(t, err)
	require.EqualValues(t, len(body), n)
}

func TestPrefixKeys(t *testing.T) {
	eachBucket(t, func(t *testing.T, b recstore.Bucket) {
		org, sess := uuid.New(), uuid.New()
		p := b.WithPrefix("orgs/")
		dir := "orgs/" + org.String() + "/" + sess.String() + "/"
		assert.Equal(t, dir+"00000007.gz", p.Key(org, sess, 7))
		assert.Equal(t, dir+"manifest.json", p.ManifestKey(org, sess))
		assert.Equal(t, "a/b/"+dir[len("orgs/"):]+"manifest.json", b.WithPrefix("a/").WithPrefix("b/").ManifestKey(org, sess))

		put(t, p, org, sess, 0, "x")
		assert.Equal(t, "x", read(t, p, org, sess, 0))
		_, err := b.Get(t.Context(), org, sess, 0, "")
		require.ErrorIs(t, err, fs.ErrNotExist, "the unprefixed key is another object")
		got, err := object(t, b, p.Key(org, sess, 0))
		require.NoError(t, err)
		assert.Equal(t, "x", got)
		putObject(t, p, "export.tar.gz", "tar")
		got, err = object(t, b, "orgs/export.tar.gz")
		require.NoError(t, err)
		assert.Equal(t, "tar", got)

		require.NoError(t, p.Delete(t.Context(), org, sess, []recordings.Object{{Key: p.Key(org, sess, 0)}}))
		_, err = p.Get(t.Context(), org, sess, 0, "")
		require.ErrorIs(t, err, fs.ErrNotExist)
	})
	t.Run("s3 delete of an unprefixed key", func(t *testing.T) {
		s, f := fakeStore(t)
		org, sess := uuid.New(), uuid.New()
		p := s.WithPrefix("orgs/")
		require.ErrorContains(t, p.Delete(t.Context(), org, sess, []recordings.Object{{Key: s.Key(org, sess, 0)}}), "not an object of recording")
		assert.Empty(t, f.Requests())
	})
}

func TestPutObject(t *testing.T) {
	eachBucket(t, func(t *testing.T, b recstore.Bucket) {
		putObject(t, b, "a/small", "hello")
		putObject(t, b, "a/empty", "")
		for key, want := range map[string]string{"a/small": "hello", "a/empty": ""} {
			got, err := object(t, b, key)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		}
		_, err := object(t, b, "a/missing")
		require.ErrorIs(t, err, fs.ErrNotExist)
		putObject(t, b, "b/kept", "k")
		require.NoError(t, b.DeleteObject(t.Context(), "a/small"))
		require.NoError(t, b.DeleteObject(t.Context(), "a/small"), "nothing left to delete")
		_, err = object(t, b, "a/small")
		require.ErrorIs(t, err, fs.ErrNotExist)
		got, err := object(t, b, "b/kept")
		require.NoError(t, err)
		assert.Equal(t, "k", got)
	})
}

func TestPutObjectCutSource(t *testing.T) {
	eachBucket(t, func(t *testing.T, b recstore.Bucket) {
		if s, ok := b.(*recstore.S3); ok {
			recstore.SetParts(s, 4, 10)
		}
		for name, body := range map[string]string{"short": "ab", "long": "abcdefghij"} {
			src := io.MultiReader(strings.NewReader(body), iotest.ErrReader(io.ErrUnexpectedEOF))
			_, err := b.PutObject(t.Context(), name, src)
			require.ErrorIs(t, err, io.ErrUnexpectedEOF, name)
			_, err = object(t, b, name)
			require.ErrorIs(t, err, fs.ErrNotExist, "a cut source leaves no object: "+name)
		}
	})
}

func TestPutObjectMultipart(t *testing.T) {
	const mib = 1 << 20
	body := bytes.Repeat([]byte("0123456789abcdef"), 11*mib/16)
	parts := func(f *fakes3.Server) (n []fakes3.Request) {
		for _, r := range f.Requests() {
			if strings.Contains(r.Query, "partNumber") {
				n = append(n, r)
			}
		}
		return n
	}
	t.Run("parts", func(t *testing.T) {
		s, f := fakeStore(t)
		recstore.SetParts(s, 5*mib, 10)
		n, err := s.PutObject(t.Context(), "o/big", bytes.NewReader(body))
		require.NoError(t, err)
		assert.EqualValues(t, len(body), n)
		require.Len(t, parts(f), 3)
		for _, r := range parts(f) {
			assert.NotEmpty(t, r.Header.Get("Content-MD5"), r.Query)
		}
		got, err := object(t, s, "o/big")
		require.NoError(t, err)
		assert.Equal(t, string(body), got)
		assert.Zero(t, f.Uploads())
	})
	for name, c := range map[string]struct{ most, fail int }{"second part fails": {10, 2}, "too many parts": {2, 0}} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			recstore.SetParts(s, 5*mib, c.most)
			f.Intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if c.fail == 0 || r.URL.Query().Get("partNumber") != "2" {
					return false
				}
				fakes3.Error(w, http.StatusForbidden, "AccessDenied")
				return true
			}
			_, err := s.PutObject(t.Context(), "o/big", bytes.NewReader(body))
			require.Error(t, err)
			assert.Zero(t, f.Uploads(), "the upload is aborted")
			assert.Zero(t, f.Count("o/"))
		})
	}
}

// TestGetObjectIdle: a download has no total limit but ends when no byte
// comes for the idle time.
func TestGetObjectIdle(t *testing.T) {
	answer := func(pause time.Duration, n int) func(w http.ResponseWriter, r *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Length", "5")
			for range n {
				_, _ = w.Write([]byte("x"))
				w.(http.Flusher).Flush()
				select {
				case <-time.After(pause):
				case <-r.Context().Done():
					return true
				}
			}
			<-r.Context().Done()
			return true
		}
	}
	t.Run("slow but steady", func(t *testing.T) {
		s, f := fakeStore(t)
		recstore.SetIdle(s, 500*time.Millisecond)
		f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Length", "5")
			for range 5 {
				time.Sleep(150 * time.Millisecond)
				_, _ = w.Write([]byte("x"))
				w.(http.Flusher).Flush()
			}
			return true
		}
		got, err := object(t, s, "o/slow")
		require.NoError(t, err)
		assert.Equal(t, "xxxxx", got)
	})
	t.Run("stalled", func(t *testing.T) {
		s, f := fakeStore(t)
		recstore.SetIdle(s, 100*time.Millisecond)
		f.Intercept = answer(0, 2)
		start := time.Now()
		_, err := object(t, s, "o/stalled")
		require.Error(t, err)
		assert.Less(t, time.Since(start), 5*time.Second)
	})
}

// countingTransport counts the requests of an HTTP client.
type countingTransport struct{ n int }

func (c *countingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n++
	return http.DefaultTransport.RoundTrip(r)
}

// TestNewS3OwnClient: a store with its own HTTP client sends through it, and
// never signs with the credentials of the server.
func TestNewS3OwnClient(t *testing.T) {
	f := fakes3.New(t)
	cfg := config.RecordingsS3{Endpoint: f.URL, Bucket: fakes3.Bucket, Region: "us-east-1", AccessKey: "ak", SecretKey: "sk"}
	rt := &countingTransport{}
	s, err := recstore.NewS3(t.Context(), cfg, &http.Client{Transport: rt}, nil)
	require.NoError(t, err)
	putObject(t, s, "o", "x")
	assert.Equal(t, 1, rt.n)

	cfg.AccessKey = ""
	_, err = recstore.NewS3(t.Context(), cfg, &http.Client{Transport: rt}, nil)
	require.Error(t, err)
	assert.Equal(t, 1, rt.n)
}

func TestObjectKeyRefused(t *testing.T) {
	s, f := fakeStore(t)
	for _, b := range []recstore.Bucket{s, s.WithPrefix("orgs/"), recstore.NewFS(t.TempDir())} {
		for _, key := range []string{"", ".", "/o", "o/", "../o", "a//b", "a/../b"} {
			_, err := b.PutObject(t.Context(), key, strings.NewReader("x"))
			assert.Error(t, err, key)
			_, err = b.GetObject(t.Context(), key)
			assert.Error(t, err, key)
			assert.Error(t, b.DeleteObject(t.Context(), key), key)
		}
	}
	assert.Empty(t, f.Requests())
}
