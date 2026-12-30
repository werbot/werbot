package mcpserver

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
)

// fakeStream is the gateway end of one stream of fakeStreams.
type fakeStream struct {
	net.Conn
	n    int           // the first is 1
	gone chan struct{} // closed when the client closed its end
}

// fakeStreams is a gateway whose streams serve one request after another with
// serve, until it reports false or the client leaves; it keeps the requests
// as "<stream> <method> <target>".
type fakeStreams struct {
	serve func(s fakeStream, r *http.Request) bool

	mu     sync.Mutex
	opened []fakeStream
	got    []string
}

func (g *fakeStreams) dial(context.Context) (net.Conn, error) {
	local, remote := net.Pipe()
	g.mu.Lock()
	s := fakeStream{Conn: remote, n: len(g.opened) + 1, gone: make(chan struct{})}
	g.opened = append(g.opened, s)
	g.mu.Unlock()
	go func() {
		defer s.Close() //nolint:errcheck // the end of a fake
		br := bufio.NewReader(s)
		for {
			r, err := http.ReadRequest(br)
			if err != nil {
				close(s.gone)
				return
			}
			if r.Header.Get("X-Unread") == "" {
				_, _ = io.Copy(io.Discard, r.Body)
			}
			g.mu.Lock()
			g.got = append(g.got, fmt.Sprintf("%d %s %s", s.n, r.Method, r.RequestURI))
			g.mu.Unlock()
			if !g.serve(s, r) {
				return
			}
		}
	}()
	return local, nil
}

func (g *fakeStreams) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string{}, g.got...)
}

func (g *fakeStreams) stream(n int) fakeStream {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.opened[n-1]
}

// echoTarget answers r with its target and keeps the stream.
func echoTarget(s fakeStream, r *http.Request) bool {
	_, err := io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Length: "+strconv.Itoa(len(r.RequestURI))+"\r\n\r\n"+r.RequestURI)
	return err == nil
}

// get calls http_request for path and requires that its own answer came.
func get(t *testing.T, cs *mcp.ClientSession, path string) {
	t.Helper()
	require.Equal(t, path, httpRequest(t, cs, map[string]any{"path": path}).Body, "the answer to another request")
}
