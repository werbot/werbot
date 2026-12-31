package webui_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/webui"
)

// lateEOF is a request body whose reads after the first one wait for answered,
// as when the API server answers before the proxy has seen the end of the body.
type lateEOF struct {
	io.ReadCloser
	answered <-chan struct{}
	looked   chan<- struct{} // gets a value after each such read
	started  bool
}

func (b *lateEOF) Read(p []byte) (int, error) {
	if !b.started {
		b.started = true
		return b.ReadCloser.Read(p)
	}
	<-b.answered
	defer func() { b.looked <- struct{}{} }()
	return b.ReadCloser.Read(p)
}

// An answer that starts before the proxy has seen the end of the request body
// reaches the client whole.
func TestProxyAnswerBeforeBodyEnd(t *testing.T) {
	for _, path := range []string{"/mcp", "/werbot.v1.AuthService/Login"} {
		t.Run(path, func(t *testing.T) {
			answered, looked := make(chan struct{}), make(chan struct{}, 8)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.ReadAll(r.Body)
				_, _ = io.WriteString(w, "one ")
				w.(http.Flusher).Flush()
				<-looked
				select {
				case <-r.Context().Done(): // the proxy dropped the connection
				case <-time.After(200 * time.Millisecond):
				}
				_, _ = io.WriteString(w, "two")
			}))
			defer upstream.Close()
			h, err := webui.Handler(webui.Config{APIURL: upstream.URL}, fstest.MapFS{}, new(atomic.Bool), metrics.NewRegistry(), slog.New(slog.DiscardHandler))
			require.NoError(t, err)
			web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				r.Body = &lateEOF{ReadCloser: r.Body, answered: answered, looked: looked}
				h.ServeHTTP(w, r)
			}))
			defer web.Close()
			answer := sync.OnceFunc(func() { close(answered) })
			defer answer() // before the servers wait for their handlers

			res, err := http.Post(web.URL+path, "application/json", strings.NewReader(`{}`))
			require.NoError(t, err)
			defer func() { _ = res.Body.Close() }()
			first := make([]byte, 4)
			_, err = io.ReadFull(res.Body, first)
			require.NoError(t, err)
			answer()
			rest, err := io.ReadAll(res.Body)
			require.NoError(t, err)
			assert.Equal(t, "one two", string(first)+string(rest))
		})
	}
}
