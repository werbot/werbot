package recstore_test

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestS3LegalHoldOf: the answer is that of the version asked for, and an object that
// never had a legal hold has none, in the words of AWS, SeaweedFS and Ceph. Every other
// answer is an error with the code of the storage, never a no: also a document
// without a status.
func TestS3LegalHoldOf(t *testing.T) {
	s, f := fakeStore(t)
	org, sess := uuid.New(), uuid.New()
	held := recordings.Object{Key: session.ChunkKey(org, sess, 0), Version: put(t, s, org, sess, 0, "x")}
	free := recordings.Object{Key: held.Key, Version: put(t, s, org, sess, 0, "y")}
	require.NoError(t, s.LegalHold(t.Context(), held, true))
	for o, want := range map[recordings.Object]bool{held: true, free: false} {
		on, err := s.LegalHoldOf(t.Context(), o)
		require.NoError(t, err)
		assert.Equal(t, want, on)
		r := f.Requests()[len(f.Requests())-1]
		assert.Equal(t, "GET /werbot-test/"+o.Key, r.Line)
		assert.Contains(t, r.Query, "legal-hold")
		assert.Contains(t, r.Query, "versionId="+o.Version)
	}

	var status int
	var answer string
	f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		if status == http.StatusOK {
			_, _ = io.WriteString(w, answer)
		} else {
			fakes3.Error(w, status, answer)
		}
		return true
	}
	for _, code := range []string{"NoSuchObjectLockConfiguration", "NoSuchObjectLegalHold", "ObjectLockConfigurationNotFoundError"} {
		status, answer = http.StatusNotFound, code
		on, err := s.LegalHoldOf(t.Context(), held)
		require.NoError(t, err, code)
		assert.False(t, on, code)
	}
	for _, c := range []struct {
		status       int
		answer, code string
	}{
		{http.StatusForbidden, "AccessDenied", "AccessDenied"},
		{http.StatusBadRequest, "InvalidRequest", "InvalidRequest"}, // a bucket without Object Lock
		{http.StatusNotFound, "NoSuchVersion", "NoSuchVersion"},
		{http.StatusNotImplemented, "NotImplemented", "NotImplemented"},
		{http.StatusOK, `<LegalHold></LegalHold>`, "not an S3 answer"},
		{http.StatusOK, `<LegalHold><Status>MAYBE</Status></LegalHold>`, "not an S3 answer"},
	} {
		status, answer = c.status, c.answer
		on, err := s.LegalHoldOf(t.Context(), held)
		require.EqualError(t, err, "recstore: legal hold of "+held.Key+": "+c.code)
		assert.False(t, on)
	}
}

// TestS3LegalHoldOffIsSentOnce: a legal hold is turned on with the repetitions of the
// client, and off with one request: after a lost answer it can have worked, and the
// legal hold that the next request would turn off can be somebody else's.
func TestS3LegalHoldOffIsSentOnce(t *testing.T) {
	s, f := fakeStore(t)
	o := recordings.Object{Key: "k", Version: "1"}
	f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		fakes3.Error(w, http.StatusInternalServerError, "InternalError")
		return true
	}
	for on, want := range map[bool]int{true: 3, false: 1} {
		before := len(f.Requests())
		require.ErrorContains(t, s.LegalHold(t.Context(), o, on), "InternalError")
		n := 0
		for _, r := range f.Requests()[before:] {
			if strings.Contains(r.Query, "legal-hold") {
				n++
			}
		}
		assert.Equal(t, want, n, "on: %t", on)
	}
}

// TestS3LegalHoldSentOnce: only the answer to the first request says that nothing changed: an
// error after a repetition can hide that a request before it worked, whatever its code is. The
// text of the error is the code alone.
func TestS3LegalHoldSentOnce(t *testing.T) {
	s, f := fakeStore(t)
	o := recordings.Object{Key: "k", Version: "1"}
	for _, c := range []struct {
		answers []string // the last one again and again; "" closes the connection
		once    bool
	}{
		{[]string{"AccessDenied"}, true},
		{[]string{"InternalError", "AccessDenied"}, false},
		{[]string{"InternalError", "SlowDown"}, false},
		{[]string{"", "AccessDenied"}, false},
		{[]string{"SlowDown"}, false},
	} {
		n := 0
		f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
			code := c.answers[min(n, len(c.answers)-1)]
			n++
			if code == "" {
				panic(http.ErrAbortHandler)
			}
			fakes3.Error(w, map[string]int{"AccessDenied": http.StatusForbidden, "InternalError": http.StatusInternalServerError,
				"SlowDown": http.StatusServiceUnavailable}[code], code)
			return true
		}
		err := s.LegalHold(t.Context(), o, true)
		require.EqualError(t, err, "recstore: legal hold k: "+c.answers[len(c.answers)-1], "%v", c.answers)
		assert.Equal(t, c.once, errors.Is(err, recordings.ErrSentOnce), "%v", c.answers)
		assert.Equal(t, c.once, n == 1, "%v", c.answers)
	}
	f.Intercept = func(http.ResponseWriter, *http.Request) bool { panic(http.ErrAbortHandler) }
	err := s.LegalHold(t.Context(), o, false)
	require.NotErrorIs(t, err, recordings.ErrSentOnce, "one request, but no answer")
	require.NotErrorIs(t, err, recordings.ErrNotSent, "one request, but no answer")
}

// TestS3LegalHoldAnswers: an answer to one request that proves that nothing changed is
// recordings.ErrSentOnce, for on and for off: a refusal by S3, or by a proxy that did not ask
// it, and SlowDown. After any other the request can have worked, for a proxy or S3 itself
// can give up waiting: a status from 500, 408, a 200 with an error, half an answer.
//
// Each answer has its own bucket and they are asked together, because the client waits
// some seconds between its repetitions.
func TestS3LegalHoldAnswers(t *testing.T) {
	const page = "<html><body>x</body></html>"
	document := func(code string) string { return "<Error><Code>" + code + "</Code></Error>" }
	var asked sync.WaitGroup
	for _, c := range []struct {
		status    int
		body      string
		cut       bool
		code      string
		unchanged bool
	}{
		{http.StatusForbidden, document("AccessDenied"), false, "AccessDenied", true},
		{http.StatusForbidden, page, false, "Forbidden", true},
		{http.StatusForbidden, "", false, "Forbidden", true},
		{http.StatusForbidden, document("AccessDenied"), true, "request failed", false},
		{http.StatusNotFound, page, false, "NotFound", true},
		{http.StatusForbidden, "<br>", false, "http 403", true},
		{http.StatusGatewayTimeout, "<br>", false, "http 504", false},
		{http.StatusConflict, document("OperationAborted"), false, "OperationAborted", true},
		{http.StatusMovedPermanently, document("PermanentRedirect"), false, "PermanentRedirect", true},
		{http.StatusTemporaryRedirect, page, false, "TemporaryRedirect", true},
		{http.StatusServiceUnavailable, document("SlowDown"), false, "SlowDown", true},
		{http.StatusServiceUnavailable, document("ServiceUnavailable"), false, "ServiceUnavailable", false},
		{http.StatusServiceUnavailable, page, false, "ServiceUnavailable", false},
		{http.StatusInternalServerError, document("InternalError"), false, "InternalError", false},
		{http.StatusInternalServerError, page, false, "InternalServerError", false},
		{http.StatusNotImplemented, page, false, "NotImplemented", false},
		{http.StatusBadGateway, page, false, "BadGateway", false},
		{http.StatusBadGateway, "", false, "BadGateway", false},
		{http.StatusGatewayTimeout, page, false, "GatewayTimeout", false},
		{http.StatusGatewayTimeout, "", false, "GatewayTimeout", false},
		{http.StatusRequestTimeout, page, false, "RequestTimeout", false},
		{http.StatusRequestTimeout, document("Slow"), false, "Slow", false},
		{http.StatusBadRequest, document("RequestTimeout"), false, "RequestTimeout", false},
		{http.StatusOK, document("InternalError"), false, "InternalError", false},
		{http.StatusOK, document("AccessDenied"), false, "AccessDenied", false},
		{http.StatusOK, document("SlowDown"), false, "SlowDown", false},
	} {
		s, f := fakeStore(t)
		var n atomic.Int32
		f.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
			n.Add(1)
			if c.cut {
				w.Header().Set("Content-Length", "1000")
			}
			if c.status/100 == 3 {
				w.Header().Set("Location", f.URL+"/other")
			}
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
			if c.cut {
				panic(http.ErrAbortHandler)
			}
			return true
		}
		asked.Go(func() {
			for _, on := range []bool{true, false} {
				n.Store(0)
				err := s.LegalHold(t.Context(), recordings.Object{Key: "k", Version: "1"}, on)
				assert.EqualError(t, err, "recstore: legal hold k: "+c.code, "%d %q", c.status, c.body)
				assert.Equal(t, c.unchanged && n.Load() == 1, errors.Is(err, recordings.ErrSentOnce), "%d %q on=%t: %d requests", c.status, c.body, on, n.Load())
				assert.NotErrorIs(t, err, recordings.ErrNotSent, "%d %q", c.status, c.body)
				if !on {
					assert.EqualValues(t, 1, n.Load())
				}
			}
		})
	}
	asked.Wait()
}

// TestS3LockLegalHoldOf: the flags of a real server, by version: never set, on, off,
// and no such version. An object without one never makes the bucket look unreadable.
func TestS3LockLegalHoldOf(t *testing.T) {
	s, _, _ := s3LockBucket(t, s3LockStand(t))
	org, sess := uuid.New(), uuid.New()
	first := recordings.Object{Key: session.ChunkKey(org, sess, 0), Version: put(t, s, org, sess, 0, "x")}
	second := recordings.Object{Key: first.Key, Version: put(t, s, org, sess, 0, "y")}
	is := func(o recordings.Object, want bool, when string) {
		t.Helper()
		on, err := s.LegalHoldOf(t.Context(), o)
		require.NoError(t, err, when)
		assert.Equal(t, want, on, when)
	}
	is(first, false, "never set")
	require.NoError(t, s.LegalHold(t.Context(), first, true))
	is(first, true, "on")
	is(second, false, "another version")
	require.NoError(t, s.LegalHold(t.Context(), first, false))
	is(first, false, "off")
	require.NoError(t, s.Delete(t.Context(), org, sess, []recordings.Object{first}))
	_, err := s.LegalHoldOf(t.Context(), first)
	require.ErrorContains(t, err, "NoSuch", "deleted")
}
