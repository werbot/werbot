package gateway

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A request whose client does not finish its body ends with its session, before
// the pipeline gives up waiting for it: one that reads the body, and one that
// closes it, which over HTTP/1.1 reads on.
func TestHTTPEndFreesBlockedRead(t *testing.T) {
	read := func(body io.ReadCloser) error { _, err := io.Copy(io.Discard, body); return err }
	for _, tc := range []struct {
		proto int
		wait  func(body io.ReadCloser) error
	}{{1, read}, {2, read}, {1, io.ReadCloser.Close}} {
		e, reading, returned := newHTTPEnv(t), make(chan struct{}), make(chan struct{})
		srv, _, end, done := e.serveWith(t, tc.proto, new(atomic.Int32), func(_ http.ResponseWriter, r *http.Request) {
			defer close(returned)
			_, err := io.ReadFull(r.Body, make([]byte, len("begun")))
			assert.NoError(t, err)
			close(reading)
			assert.Error(t, tc.wait(r.Body), "HTTP/%d: the body did not end", tc.proto)
		})
		body, begun := io.Pipe()
		t.Cleanup(func() { _ = begun.Close() })
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/", body)
		require.NoError(t, err)
		go func() {
			if res, err := srv.Client().Do(req); err == nil {
				_ = res.Body.Close()
			}
		}()
		_, err = io.WriteString(begun, "begun")
		require.NoError(t, err)
		<-reading
		end(nil)
		requireReturns(t, returned, done, time.Now(), 3*answerGrace)
	}
}

// The end of a session does not reach the next request of an HTTP/1.1
// connection, which is another session's, nor an upgrade by it: not after a
// handler that answered in time, nor after one that went on once its answer was
// out, nor when the body of the request ended only after the session.
func TestHTTPEndSparesNextRequest(t *testing.T) {
	for name, late := range map[string]time.Duration{"in time": 0, "late": answerGrace + answerGrace/2} {
		for _, tc := range []struct{ request, body, next, answer string }{
			{"none", "", "/upgrade", "upgraded"},
			{"read", "body", "/", "answered"},
			{"closed", "body", "/", "answered"},
			{"read after the end", "body", "/", "answered"},
		} {
			// The sessions start one by one, for they share the registry of connectors.
			e, reading := newHTTPEnv(t), make(chan struct{})
			ending, end, done := e.sessionWith(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/ending/read after the end":
					_, _ = io.ReadFull(r.Body, make([]byte, len(tc.body)))
					close(reading)
					fallthrough
				case "/ending/read":
					_, err := io.Copy(io.Discard, r.Body)
					assert.NoError(t, err)
				case "/ending/closed":
					_ = r.Body.Close()
				}
				w.Header().Set("Content-Length", "2")
				_, _ = io.WriteString(w, "ok")
				_ = http.NewResponseController(w).Flush()
				<-r.Context().Done()
				time.Sleep(late)
			})
			staying, _, _ := e.sessionWith(t, answerLater)
			t.Run(name+", body "+tc.request, func(t *testing.T) {
				t.Parallel()
				var conns atomic.Int32
				srv := frontServer(t, 1, &conns, twoSessions(ending, staying))
				do := func(path string, body io.Reader) string {
					req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, body)
					require.NoError(t, err)
					res, err := srv.Client().Do(req)
					require.NoError(t, err)
					defer res.Body.Close() //nolint:errcheck // test client
					if rw, ok := res.Body.(io.Writer); ok {
						_, err = io.WriteString(rw, "x")
						require.NoError(t, err)
					}
					got, err := io.ReadAll(res.Body)
					require.NoError(t, err)
					return string(got)
				}
				body := io.Reader(strings.NewReader(tc.body))
				if tc.request == "read after the end" {
					body = io.MultiReader(body, readerFunc(func([]byte) (int, error) {
						<-reading
						end(nil)
						time.Sleep(answerGrace / 2)
						return 0, io.EOF
					}))
				}
				require.Equal(t, "ok", do("/ending/"+url.PathEscape(tc.request), body))
				end(nil)
				<-done
				assert.Equal(t, tc.answer, do(tc.next, http.NoBody))
				assert.Equal(t, int32(1), conns.Load())
			})
		}
	}
}

type readerFunc func(p []byte) (int, error)

func (f readerFunc) Read(p []byte) (int, error) { return f(p) }

// answerLater answers, upgraded or not, after longer than a deadline that was
// left on the connection has.
func answerLater(w http.ResponseWriter, r *http.Request) {
	later := time.After(answerGrace + answerGrace/2)
	if r.URL.Path != "/upgrade" {
		select {
		case <-r.Context().Done():
			_, _ = io.WriteString(w, "the context of the request ended")
		case <-later:
			_, _ = io.WriteString(w, "answered")
		}
		return
	}
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer c.Close() //nolint:errcheck // test server
	_, _ = io.WriteString(c, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test\r\n\r\n")
	select {
	case <-r.Context().Done():
		return
	case <-later:
	}
	if _, err := rw.ReadByte(); err == nil {
		_, _ = io.WriteString(c, "upgraded")
	}
}
