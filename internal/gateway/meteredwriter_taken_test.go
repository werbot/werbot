package gateway

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// takenCauses are the ends that take the access away, limitCauses those that do not.
var (
	takenCauses = []error{causeRevoked, causeSupport, causeStale, errStaleHeld, causeRemoved, endCause("terminated")}
	limitCauses = []error{causeIdle, causeMax}
)

// eachEnd runs fn for every one of causes, over HTTP/1.1 and HTTP/2.
func eachEnd(t *testing.T, causes []error, fn func(t *testing.T, proto int, cause error)) {
	for proto, name := range map[int]string{1: "HTTP/1.1", 2: "HTTP/2"} {
		for _, cause := range causes {
			t.Run(name+"/"+cause.Error(), func(t *testing.T) { fn(t, proto, cause) })
		}
	}
}

// After an end that took the access away the client gets nothing more: not what the
// handler writes then, nor what net/http held of the answer. The answer is cut, not
// complete. Another request of an HTTP/2 connection goes on.
func TestHTTPEndTakesAnswer(t *testing.T) {
	eachEnd(t, takenCauses, func(t *testing.T, proto int, cause error) {
		e, started := newHTTPEnv(t), make(chan struct{})
		var conns atomic.Int32
		srv, _, end, done := e.serveWith(t, proto, &conns, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "before,")
			assert.NoError(t, http.NewResponseController(w).Flush())
			_, err := io.WriteString(w, "held,")
			assert.NoError(t, err)
			close(started)
			<-r.Context().Done()
			_, err = io.WriteString(w, "after")
			assert.ErrorIs(t, err, cause)
			assert.ErrorIs(t, http.NewResponseController(w).Flush(), cause)
			c, _, err := http.NewResponseController(w).Hijack()
			if !assert.ErrorIs(t, err, cause) && c != nil {
				_ = c.Close()
			}
		})
		res := getRoot(t, srv)
		defer res.Body.Close() //nolint:errcheck // cut
		<-started
		end(cause)
		body, err := io.ReadAll(res.Body)
		if assert.Error(t, err, "the answer looks complete") {
			assert.NotContains(t, err.Error(), "tls:", "a cut must not look like an attack")
		}
		assert.Equal(t, "before,", string(body))
		<-done
		next := getRoot(t, srv)
		require.NoError(t, next.Body.Close())
		assert.Equal(t, http.StatusServiceUnavailable, next.StatusCode, "the ended session")
		if proto == 2 {
			assert.Equal(t, int32(1), conns.Load(), "the connection goes on")
		}
	})
}

// An answer that did not begin before such an end does not come at all.
func TestHTTPEndTakesHeader(t *testing.T) {
	eachEnd(t, takenCauses, func(t *testing.T, proto int, cause error) {
		e, started := newHTTPEnv(t), make(chan struct{})
		srv, _, end, done := e.serveWith(t, proto, new(atomic.Int32), func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-r.Context().Done()
			http.Error(w, "after", http.StatusBadGateway)
		})
		go func() { <-started; end(cause) }()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/", http.NoBody) // the client does not repeat a POST
		require.NoError(t, err)
		res, err := srv.Client().Do(req)
		if err == nil {
			_ = res.Body.Close()
		}
		if assert.Error(t, err) {
			assert.NotContains(t, err.Error(), "tls:", "a cut must not look like an attack")
		}
		<-done
	})
}

// After the end by a limit the answer has its grace.
func TestHTTPEndByLimitKeepsAnswer(t *testing.T) {
	eachEnd(t, limitCauses, func(t *testing.T, proto int, cause error) {
		e, started := newHTTPEnv(t), make(chan struct{})
		srv, _, end, done := e.serveWith(t, proto, new(atomic.Int32), func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "held,")
			close(started)
			<-r.Context().Done()
			_, err := io.WriteString(w, "after")
			assert.NoError(t, err)
		})
		go func() { <-started; end(cause) }()
		res := getRoot(t, srv)
		defer res.Body.Close() //nolint:errcheck // read to its end
		body, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		assert.Equal(t, "held,after", string(body))
		<-done
	})
}
