package recstore_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/config"
	"github.com/werbot/werbot/internal/platform/safehttp"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// bucketAt is a store on endpoint: the installation's one when hc is nil, else
// an own bucket. Both are given the logger that writes into log.
func bucketAt(t *testing.T, endpoint string, hc *http.Client, log io.Writer) *recstore.S3 {
	t.Helper()
	s, err := recstore.NewS3(t.Context(), config.RecordingsS3{
		Endpoint: endpoint, Bucket: fakes3.Bucket, Region: "us-east-1", AccessKey: "ak", SecretKey: "sk",
	}, hc, slog.New(slog.NewTextHandler(log, nil)))
	require.NoError(t, err)
	return s
}

func errorCodeOf(t *testing.T, err error) string {
	t.Helper()
	var code interface{ ErrorCode() string }
	require.ErrorAs(t, err, &code)
	return code.ErrorCode()
}

// TestBucketErrorsCarryCodeOnly: a failed request names the operation and the
// S3 code, nothing of the answer, the address or the key id; the installation's
// bucket alone logs the whole cause.
func TestBucketErrorsCarryCodeOnly(t *testing.T) {
	for name, hc := range map[string]*http.Client{"installation": nil, "own": {}} {
		t.Run(name, func(t *testing.T) {
			f := fakes3.New(t)
			var log bytes.Buffer
			s := bucketAt(t, f.URL, hc, &log)
			org, sess := uuid.New(), uuid.New()
			f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
				w.Header().Set("Content-Type", "application/xml")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>LEAK-ak</Message></Error>`))
				return true
			}
			calls := map[string]func() error{
				"put":    func() error { _, err := s.Put(t.Context(), org, sess, 0, []byte("x")); return err },
				"get":    func() error { _, err := s.Get(t.Context(), org, sess, 0, ""); return err },
				"object": func() error { _, err := s.PutObject(t.Context(), "o", strings.NewReader("x")); return err },
				"read":   func() error { _, err := s.GetObject(t.Context(), "o"); return err },
				"delete": func() error { return s.DeleteObject(t.Context(), "o") },
				"list":   func() error { _, _, err := s.DeletePrefix(t.Context(), org.String()+"/"); return err },
				"lock":   func() error { _, err := s.LockConfig(t.Context()); return err },
			}
			for call, run := range calls {
				log.Reset()
				err := run()
				require.Error(t, err, call)
				for _, shown := range []string{err.Error(), fmt.Errorf("recording store: %w", err).Error()} {
					assert.Contains(t, shown, "AccessDenied", call)
					assert.NotContains(t, shown, "LEAK", call)
					assert.NotContains(t, shown, strings.TrimPrefix(f.URL, "http://"), call)
				}
				assert.Equal(t, "AccessDenied", errorCodeOf(t, err), call)
				var answer interface{ ErrorMessage() string }
				assert.False(t, errors.As(err, &answer), call+": the answer is not in the chain")
				if hc == nil {
					assert.Contains(t, log.String(), "code=AccessDenied", call)
					assert.Contains(t, log.String(), "LEAK", call)
				} else {
					assert.Empty(t, log.String(), call)
				}
			}
		})
	}
}

type failing struct{ err error }

func (f failing) RoundTrip(*http.Request) (*http.Response, error) { return nil, f.err }

// TestBucketErrorsNameTheTransportCause: a failed connection is one fixed word.
func TestBucketErrorsNameTheTransportCause(t *testing.T) {
	stall := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	t.Cleanup(stall.Close)
	untrusted := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(untrusted.Close)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closed := "http://" + l.Addr().String()
	require.NoError(t, l.Close())
	at := func(endpoint string) []string {
		return []string{endpoint, strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")}
	}
	for word, c := range map[string]struct {
		endpoint string
		client   *http.Client
	}{
		"dns":                 {"http://bucket.example.test", &http.Client{Transport: failing{&net.DNSError{Err: "no such host", Name: "bucket.example.test", IsNotFound: true}}}},
		"refused":             {closed, &http.Client{}},
		"tls":                 {untrusted.URL, &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: x509.NewCertPool(), MinVersion: tls.VersionTLS12}}}},
		"timeout":             {stall.URL, &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 50 * time.Millisecond}}},
		"address not allowed": {stall.URL, safehttp.NewStreamClient(time.Second)},
	} {
		t.Run(word, func(t *testing.T) {
			s := bucketAt(t, c.endpoint, c.client, io.Discard)
			_, err := s.Put(t.Context(), uuid.New(), uuid.New(), 0, []byte("x"))
			require.Error(t, err)
			wrapped := fmt.Errorf("recording store: %w", err).Error()
			assert.Equal(t, word, errorCodeOf(t, err), wrapped)
			assert.True(t, strings.HasSuffix(wrapped, ": put: "+word), wrapped)
			for _, hidden := range append(at(c.endpoint), "example.test", "127.0.0.1", "no such host", "x509") {
				assert.NotContains(t, wrapped, hidden)
			}
		})
	}
}

// TestBucketErrorsHideAnswerText: a code or a key of an answer never adds lines
// or length to an error.
func TestBucketErrorsHideAnswerText(t *testing.T) {
	for name, code := range map[string]string{"lines": "Bad\nforged line", "long": strings.Repeat("A", 65), "spaces": "no such thing"} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
				fakes3.Error(w, http.StatusForbidden, code)
				return true
			}
			err := s.DeleteObject(t.Context(), "o")
			require.Error(t, err)
			assert.Equal(t, "http 403", errorCodeOf(t, err))
			assert.NotContains(t, err.Error(), code)
		})
	}
	t.Run("per key", func(t *testing.T) {
		s, f := fakeStore(t)
		org, sess := uuid.New(), uuid.New()
		orgObjects(t, s, org)
		f.Intercept = answer("delete", "<DeleteResult><Error><Key>forged.example.test\nb</Key><Code>c\nd</Code></Error></DeleteResult>")
		_, _, prefixErr := s.DeletePrefix(t.Context(), org.String()+"/")
		recordingErr := s.Delete(t.Context(), org, sess, []recordings.Object{{Key: s.Key(org, sess, 0)}})
		for _, err := range []error{prefixErr, recordingErr} {
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "forged")
			assert.NotContains(t, err.Error(), "\n")
			assert.Contains(t, err.Error(), "unknown code")
		}
	})
}

// TestBucketBodyErrorsCarryCodeOnly: an error while a body is read shows no
// address either, and an idle stop is a timeout, not a canceled caller.
func TestBucketBodyErrorsCarryCodeOnly(t *testing.T) {
	reset := func(w http.ResponseWriter, _ *http.Request) bool {
		w.Header().Set("Content-Length", "10")
		_, _ = w.Write([]byte("abc"))
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			time.Sleep(100 * time.Millisecond) // the reader takes the headers first
			_ = conn.(*net.TCPConn).SetLinger(0)
			_ = conn.Close()
		}
		return true
	}
	org, sess := uuid.New(), uuid.New()
	for name, open := range map[string]func(s *recstore.S3) (io.ReadCloser, error){
		"chunk":  func(s *recstore.S3) (io.ReadCloser, error) { return s.Get(t.Context(), org, sess, 0, "") },
		"object": func(s *recstore.S3) (io.ReadCloser, error) { return s.GetObject(t.Context(), "o") },
	} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			f.Intercept = reset
			rc, err := open(s)
			require.NoError(t, err)
			defer rc.Close()
			_, err = io.ReadAll(rc)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "127.0.0.1")
			assert.Equal(t, "request failed", errorCodeOf(t, err))
		})
	}
	stalled := func(body bool) func(w http.ResponseWriter, r *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if body {
				w.Header().Set("Content-Length", "10")
				_, _ = w.Write([]byte("abc"))
				w.(http.Flusher).Flush()
			}
			<-r.Context().Done()
			return true
		}
	}
	for name, body := range map[string]bool{"stalled body": true, "no answer": false} {
		t.Run(name, func(t *testing.T) {
			s, f := fakeStore(t)
			recstore.SetIdle(s, 100*time.Millisecond)
			f.Intercept = stalled(body)
			rc, err := s.GetObject(t.Context(), "o")
			if err == nil {
				_, err = io.ReadAll(rc)
				require.NoError(t, rc.Close())
			}
			require.Error(t, err)
			assert.Equal(t, "timeout", errorCodeOf(t, err))
			assert.NotErrorIs(t, err, context.Canceled)
		})
	}
}

// TestBucketLogSkipsCanceled: a caller that left is no failure of the bucket; a
// bucket that sends nothing is one.
func TestBucketLogSkipsCanceled(t *testing.T) {
	f := fakes3.New(t)
	var log bytes.Buffer
	s := bucketAt(t, f.URL, nil, &log)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, s.DeleteObject(ctx, "o"), context.Canceled)
	assert.Empty(t, log.String())

	f.Intercept = func(_ http.ResponseWriter, r *http.Request) bool { <-r.Context().Done(); return true }
	recstore.SetIdle(s, 100*time.Millisecond)
	_, err := s.GetObject(t.Context(), "o")
	require.Error(t, err)
	assert.Equal(t, "timeout", errorCodeOf(t, err))
	assert.Equal(t, 1, strings.Count(log.String(), "level=WARN"), log.String())
	assert.Contains(t, log.String(), "code=timeout")
}

// tries counts the attempts of a client.
type tries struct {
	http.RoundTripper
	n int
}

func (c *tries) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n++
	return c.RoundTripper.RoundTrip(r)
}

// TestRefusedAddressOnce: an address that must not be reached is tried once, so
// that its refusal does not end as a timeout; a failure of the bucket is tried
// again.
func TestRefusedAddressOnce(t *testing.T) {
	f := fakes3.New(t)
	f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Error(w, http.StatusServiceUnavailable, "SlowDown")
		return true
	}
	for _, tt := range []struct {
		client *http.Client
		code   string
		many   bool
	}{{safehttp.NewStreamClient(5 * time.Second), "address not allowed", false}, {f.Client(), "SlowDown", true}} {
		c := &tries{RoundTripper: tt.client.Transport}
		tt.client.Transport = c
		_, err := bucketAt(t, f.URL, tt.client, io.Discard).PutObject(t.Context(), "x", strings.NewReader("x"))
		require.ErrorContains(t, err, tt.code)
		assert.Equal(t, tt.many, c.n > 1, "%s: %d attempts", tt.code, c.n)
	}
}
