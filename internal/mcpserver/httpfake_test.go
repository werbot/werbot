package mcpserver

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// siteAPI is srvAPI with the site resource "cloud".
func siteAPI(t *testing.T) *fakeAPI {
	a := srvAPI(t)
	a.resources = append(a.resources, &werbotv1.AccessibleResource{Id: "id-cloud", Name: "cloud", Type: "site", Allowed: true})
	return a
}

// streamBackend is a fakeBackend whose streams open with dial.
type streamBackend struct {
	*fakeBackend
	dial func(context.Context) (net.Conn, error)
}

func (b streamBackend) Dial(ctx context.Context, resource string) (net.Conn, error) {
	b.mu.Lock()
	b.dials = append(b.dials, resource)
	b.mu.Unlock()
	return b.dial(ctx)
}

// site is the application behind the streams of a session: it answers every
// request with answer and keeps the requests as they came.
type site struct {
	srv    *httptest.Server
	answer http.HandlerFunc

	mu   sync.Mutex
	reqs []siteRequest
}

type siteRequest struct {
	method, target, host, body string
	header                     http.Header
	closes                     bool
	length                     int64 // of the body; -1: unknown
	encoding                   []string
}

func newSite(t *testing.T, answer http.HandlerFunc) *site {
	t.Helper()
	s := &site{answer: answer}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.reqs = append(s.reqs, siteRequest{r.Method, r.RequestURI, r.Host, string(body), r.Header, r.Close, r.ContentLength, r.TransferEncoding})
		s.mu.Unlock()
		s.answer(w, r)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *site) dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "tcp", s.srv.Listener.Addr().String())
}

func (s *site) seen() []siteRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.reqs)
}

// siteServer is an MCP client of a server whose streams open with dial.
func siteServer(t *testing.T, a *fakeAPI, dial func(context.Context) (net.Conn, error)) (*mcp.ClientSession, *fakeBackend) {
	t.Helper()
	return runServer(t, a, dial, withRun(uuid.New()))
}

// runServer is siteServer with the runs of before; its warm streams close
// with the test.
func runServer(t *testing.T, a *fakeAPI, dial func(context.Context) (net.Conn, error),
	before func(context.Context, RunRequest) (context.Context, error)) (*mcp.ClientSession, *fakeBackend) {
	t.Helper()
	b := streamBackend{newFakeBackend(a, nil), dial}
	w := NewWarmPool(b.Dial, WarmIdle)
	t.Cleanup(func() { _ = w.Close() })
	return connectServer(t, b, ServerOptions{BeforeCall: before, Warm: w}), b.fakeBackend
}

// refuseHTTP answers 403 with body as the gateway does for itself.
func refuseHTTP(w http.ResponseWriter, body string) {
	w.Header().Set("Werbot-Answer", "gateway")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, body)
}

// answering is a dial whose gateway end reads the head of the request, not
// its body, then runs serve and closes.
func answering(t *testing.T, serve func(net.Conn)) func(context.Context) (net.Conn, error) {
	return func(context.Context) (net.Conn, error) {
		local, remote := net.Pipe()
		go func() {
			defer remote.Close() //nolint:errcheck // the end of a fake
			if _, err := http.ReadRequest(bufio.NewReaderSize(remote, 16)); err != nil {
				t.Errorf("read the request: %v", err)
				return
			}
			serve(remote)
		}()
		return local, nil
	}
}

// httpRequest calls http_request on cloud with args over a GET of "/".
func httpRequest(t *testing.T, cs *mcp.ClientSession, args map[string]any) HTTPOutput {
	t.Helper()
	return decode[HTTPOutput](t, callTool(t, cs, "http_request", siteArgs(args)))
}

func siteArgs(args map[string]any) map[string]any {
	out := map[string]any{"resource": "cloud", "method": "GET", "path": "/"}
	for k, v := range args {
		out[k] = v
	}
	return out
}

// lastStatus is what the last finished tool call recorded.
func lastStatus(t *testing.T, a *fakeAPI) string {
	t.Helper()
	fin := finishes(a)
	require.NotEmpty(t, fin)
	return fin[len(fin)-1].status
}
