// Package fronttest is an HTTP/2 client that reads its connection only when a
// test says so, unlike that of net/http. It is for _test.go files only.
package fronttest

import (
	"bytes"
	"crypto/tls"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// SocketBuffer is a size for the socket buffers of a test: a set size does not
// grow, so a connection nobody reads is full after a few hundred KiB for good.
const SocketBuffer = 16 << 10

const window = 1 << 30 // of a stream and of the connection: only the sockets hold the server back

// Client is one HTTP/2 connection.
type Client struct {
	fr *http2.Framer
	id uint32 // of the last stream; before the first one -1, streams of a client are odd
}

// Dial connects to the server at addr with cfg, which names it; the connection
// closes with the test.
func Dial(t testing.TB, addr string, cfg *tls.Config) *Client {
	t.Helper()
	raw, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = raw.Close() })
	require.NoError(t, raw.(*net.TCPConn).SetReadBuffer(SocketBuffer))
	require.NoError(t, raw.SetDeadline(time.Now().Add(time.Minute)))
	cfg = cfg.Clone()
	cfg.NextProtos = []string{http2.NextProtoTLS}
	conn := tls.Client(raw, cfg)
	require.NoError(t, conn.Handshake()) //nolint:noctx // raw has a deadline
	require.Equal(t, http2.NextProtoTLS, conn.ConnectionState().NegotiatedProtocol)
	_, err = conn.Write([]byte(http2.ClientPreface))
	require.NoError(t, err)
	c := &Client{fr: http2.NewFramer(conn, conn), id: ^uint32(0)}
	require.NoError(t, c.fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: window}))
	require.NoError(t, c.fr.WriteWindowUpdate(0, window))
	return c
}

// Get sends a GET of target with the header pairs k, v, … and reads nothing.
func (c *Client) Get(t testing.TB, target string, kv ...string) {
	t.Helper()
	u, err := url.Parse(target)
	require.NoError(t, err)
	var block bytes.Buffer
	enc := hpack.NewEncoder(&block)
	fields := append([]string{":method", "GET", ":scheme", "https", ":authority", u.Host, ":path", u.RequestURI()}, kv...)
	for i := 0; i+1 < len(fields); i += 2 {
		require.NoError(t, enc.WriteField(hpack.HeaderField{Name: strings.ToLower(fields[i]), Value: fields[i+1]}))
	}
	c.id += 2
	require.NoError(t, c.fr.WriteHeaders(http2.HeadersFrameParam{StreamID: c.id, BlockFragment: block.Bytes(), EndStream: true, EndHeaders: true}))
}

// ReadBody reads the connection until its last stream ends and returns how many
// bytes of body came.
func (c *Client) ReadBody(t testing.TB) (n int) {
	t.Helper()
	for {
		f, err := c.fr.ReadFrame()
		require.NoError(t, err)
		if f.Header().StreamID != c.id {
			continue
		}
		require.NotEqual(t, http2.FrameRSTStream, f.Header().Type, "the server gave up the stream")
		if d, ok := f.(*http2.DataFrame); ok {
			n += len(d.Data())
		}
		if f.Header().Flags.Has(http2.FlagDataEndStream) && f.Header().Type <= http2.FrameHeaders {
			return n
		}
	}
}
