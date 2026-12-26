package httpserver_test

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

// lateBody is a body whose Read returns a byte when released is closed.
type lateBody struct {
	io.ReadCloser
	entered, released chan struct{}
}

func (b *lateBody) Read(p []byte) (int, error) {
	close(b.entered)
	<-b.released
	return copy(p, "x"), nil
}

// TestPaceReadAfterHandler: a proxy may still read the body when its handler has closed it
// and returned. That read sets no deadline: its writer is gone, and over HTTP/1.1 the
// deadline would be one of the next request on the connection.
func TestPaceReadAfterHandler(t *testing.T) {
	type late struct {
		*lateBody
		panicked chan any
	}
	held := make(chan late, 1)
	var addr atomic.Value
	h := httpserver.Pace(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/steady" {
			assert.Equal(t, addr.Load(), r.RemoteAddr, "the same connection")
			l := <-held
			close(l.released)
			assert.Nil(t, <-l.panicked)
			select {
			case <-r.Context().Done():
				http.Error(w, "ended", http.StatusServiceUnavailable)
			case <-time.After(2 * limit):
			}
			return
		}
		addr.Store(r.RemoteAddr)
		l := <-held
		go func() {
			defer func() { l.panicked <- recover() }()
			_, _ = r.Body.Read(make([]byte, 1))
		}()
		<-l.entered
		assert.NoError(t, r.Body.Close())
		held <- l
	}), limits)
	serveBoth(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/steady" {
			l := late{&lateBody{r.Body, make(chan struct{}), make(chan struct{})}, make(chan any, 1)}
			r.Body = l
			held <- l
		}
		h.ServeHTTP(w, r)
	}), func(t *testing.T, url string, hc *http.Client) {
		status, _ := post(t, hc, url+"/steady", bytes.NewReader([]byte("x")))
		require.Equal(t, http.StatusOK, status)
		status, _ = post(t, hc, url, nil)
		assert.Equal(t, http.StatusOK, status, "the next request")
	})
}

// stall opens n streams on one HTTP/2 connection to addr whose windows are as large as
// they can be, and never reads from it.
func stall(t *testing.T, addr string, n uint32) {
	t.Helper()
	conn, err := net.Dial("tcp", addr) //nolint:noctx // the test closes it
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(16<<10))
	_, err = io.WriteString(conn, http2.ClientPreface)
	require.NoError(t, err)
	const window = 1<<31 - 1
	fr := http2.NewFramer(conn, conn)
	require.NoError(t, fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: window}))
	require.NoError(t, fr.WriteWindowUpdate(0, window-65535)) // on top of what a connection begins with
	var block bytes.Buffer
	enc := hpack.NewEncoder(&block)
	for i := range n {
		block.Reset()
		for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", "x"}, {":path", "/"}} {
			require.NoError(t, enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}))
		}
		require.NoError(t, fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 2*i + 1, BlockFragment: block.Bytes(), EndHeaders: true, EndStream: true}))
	}
}

// TestPaceStalledConnection: a client that takes no byte from an HTTP/2 connection loses
// all its handlers, although no frame that would end a stream reaches it.
func TestPaceStalledConnection(t *testing.T) {
	assert.Equal(t, 2*time.Minute, httpserver.New("", nil).HTTP2.WriteByteTimeout)
	const streams = 4
	answer := make([]byte, 16<<20) // more than the buffers of two sockets
	entered, ended := make(chan struct{}, streams), make(chan error, streams)
	srv := start(t, httpserver.Pace(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		_, err := w.Write(answer)
		ended <- err
	}), limits))
	stall(t, srv.Listener.Addr().String(), streams)
	late := time.After(20 * limit)
	for range streams {
		<-entered
	}
	for range streams {
		select {
		case err := <-ended:
			assert.Error(t, err)
		case <-late:
			require.Fail(t, "a handler still waits for a client that takes no byte")
		}
	}
}

// TestPaceSlowBesideUnread: on a connection that moves, an answer that is read slowly
// arrives whole beside one that nobody reads.
func TestPaceSlowBesideUnread(t *testing.T) {
	answer := make([]byte, 16<<20)
	overBoth(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(answer) }, func(t *testing.T, url string, hc *http.Client) {
		get := func() io.Reader {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
			require.NoError(t, err)
			res, err := hc.Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = res.Body.Close() })
			return res.Body
		}
		_ = get() // nobody reads this one
		slow, got := get(), int64(0)
		for err := error(nil); err == nil; {
			var n int64
			time.Sleep(beat)
			n, err = io.CopyN(io.Discard, slow, 1<<20)
			got += n
		}
		assert.EqualValues(t, len(answer), got)
	})
}
