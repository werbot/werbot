package mcpserver

import (
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// TestHTTPRequestWarmStream: the calls of a run to one resource share one
// stream; another resource and another run open their own.
func TestHTTPRequestWarmStream(t *testing.T) {
	a := siteAPI(t)
	a.resources = append(a.resources, &werbotv1.AccessibleResource{Id: "id-two", Name: "two", Type: "site", Allowed: true})
	g := &fakeStreams{serve: echoTarget}
	runs, current := []uuid.UUID{uuid.New(), uuid.New()}, 0
	cs, b := runServer(t, a, g.dial, func(ctx context.Context, _ RunRequest) (context.Context, error) {
		return WithRun(ctx, runs[current]), nil
	})
	get(t, cs, "/1")
	httpRequest(t, cs, map[string]any{"method": "POST", "path": "/2", "body": strings.Repeat("b", MaxRequestBody)})
	get(t, cs, "/3")
	assert.Equal(t, "/4", httpRequest(t, cs, map[string]any{"resource": "two", "path": "/4"}).Body)
	get(t, cs, "/5")
	current = 1
	get(t, cs, "/6")
	assert.Equal(t, []string{"1 GET /1", "1 POST /2", "1 GET /3", "2 GET /4", "1 GET /5", "3 GET /6"}, g.seen())
	_, dials := b.seen()
	assert.Equal(t, []string{"cloud", "two", "cloud"}, dials)
	assert.Contains(t, errText(t, callTool(t, cs, "db_query", map[string]any{"resource": "cloud", "query": "GET /"})), "does not accept queries")
}

// TestHTTPRequestWarmClose: a warm stream closes when it idles and when the
// pool of the server closes.
func TestHTTPRequestWarmClose(t *testing.T) {
	a := siteAPI(t)
	synctest.Test(t, func(t *testing.T) {
		g := &fakeStreams{serve: echoTarget}
		w := NewWarmPool(func(ctx context.Context, _ string) (net.Conn, error) { return g.dial(ctx) }, WarmIdle)
		cs := connectServer(t, newFakeBackend(a, nil), ServerOptions{BeforeCall: withRun(uuid.New()), Warm: w})
		get(t, cs, "/1")
		time.Sleep(WarmIdle - time.Second)
		get(t, cs, "/2")
		time.Sleep(WarmIdle + time.Second)
		<-g.stream(1).gone
		get(t, cs, "/3")
		assert.Equal(t, []string{"1 GET /1", "1 GET /2", "2 GET /3"}, g.seen())
		require.NoError(t, w.Close())
		<-g.stream(2).gone
		assert.Equal(t, "warm pool closed", errText(t, callTool(t, cs, "http_request", siteArgs(nil))))
	})
}

// TestHTTPRequestParallel: a stream in use is not shared, as with db_query;
// one of the two stays warm.
func TestHTTPRequestParallel(t *testing.T) {
	a := siteAPI(t)
	synctest.Test(t, func(t *testing.T) {
		g := &fakeStreams{serve: func(s fakeStream, r *http.Request) bool { time.Sleep(time.Second); return echoTarget(s, r) }}
		cs, _ := siteServer(t, a, g.dial)
		var wg sync.WaitGroup
		for _, path := range []string{"/1", "/2"} {
			wg.Go(func() { get(t, cs, path) })
		}
		wg.Wait()
		get(t, cs, "/3")
		assert.Len(t, g.seen(), 3)
		assert.Len(t, g.opened, 2)
	})
}

// TestHTTPRequestStreamSpent: a stream that may hold anything of the call
// before is not used again, and the next call gets its own answer.
func TestHTTPRequestStreamSpent(t *testing.T) {
	const ok = "HTTP/1.1 200 OK\r\nContent-Length: "
	answers := func(text string) func(fakeStream) { return func(s fakeStream) { _, _ = io.WriteString(s, text) } }
	for name, tc := range map[string]struct {
		args   map[string]any
		first  func(fakeStream)
		status string
	}{
		"over the limit": {nil, answers(ok + strconv.Itoa(MaxOutput+1) + "\r\n\r\n" + strings.Repeat("a", MaxOutput+1)), "ok"},
		"cut":            {nil, answers(ok + "9\r\n\r\npart"), "ok"}, // until the deadline
		"no length":      {nil, func(s fakeStream) { _, _ = io.WriteString(s, "HTTP/1.1 200 OK\r\n\r\nhi"); _ = s.Close() }, "ok"},
		"close":          {nil, answers("HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 2\r\n\r\nhi"), "ok"},
		"upgrade":        {nil, answers("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n"), "error"},
		"second answer":  {nil, answers(ok + "2\r\n\r\nhi" + ok + "5\r\n\r\nwrong"), "ok"},
		"late answer": {nil, func(s fakeStream) {
			_, _ = io.WriteString(s, ok+"2\r\n\r\nhi")
			go func() { _, _ = io.WriteString(s, ok+"5\r\n\r\nwrong") }()
		}, "ok"},
		"no answer": {nil, func(fakeStream) {}, "error"},
		"body not read": {map[string]any{"method": "POST", "headers": map[string]any{"X-Unread": "1"}, "body": strings.Repeat("b", MaxRequestBody)},
			answers("HTTP/1.1 403 Forbidden\r\nContent-Length: 2\r\n\r\nno"), "ok"},
	} {
		t.Run(name, func(t *testing.T) {
			a := siteAPI(t)
			synctest.Test(t, func(t *testing.T) {
				g := &fakeStreams{serve: func(s fakeStream, r *http.Request) bool {
					if s.n > 1 {
						return echoTarget(s, r)
					}
					tc.first(s)
					<-t.Context().Done() // the gateway leaves the stream open
					return false
				}}
				cs, _ := siteServer(t, a, g.dial)
				assert.Equal(t, tc.status, httpRequest(t, cs, tc.args).Status)
				synctest.Wait()
				get(t, cs, "/next")
				get(t, cs, "/again")
				assert.Len(t, g.seen(), 3)
				assert.Equal(t, []string{"2 GET /next", "2 GET /again"}, g.seen()[1:])
			})
		})
	}
}

// TestHTTPRequestAnswerBound: the bound of what is read is of one answer, not
// of the stream.
func TestHTTPRequestAnswerBound(t *testing.T) {
	g := &fakeStreams{serve: func(s fakeStream, _ *http.Request) bool {
		_, err := io.WriteString(s, "HTTP/1.1 200 OK\r\nContent-Length: 65536\r\n\r\n"+strings.Repeat("a", MaxOutput))
		return err == nil
	}}
	cs, _ := siteServer(t, siteAPI(t), g.dial)
	for range 2 * maxAnswer / MaxOutput {
		out := httpRequest(t, cs, nil)
		require.Equal(t, []any{MaxOutput, false}, []any{len(out.Body), out.Truncated})
	}
	assert.Len(t, g.opened, 1)
}

// cancelingConn ends the call while the read that has its answer returns.
type cancelingConn struct {
	net.Conn
	cancel func()
}

func (c cancelingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.cancel()
	return n, err
}

// TestHTTPConnCallEnded: a call that ends as its answer comes keeps the
// answer, and its stream, which it may still be closing, is not used again.
func TestHTTPConnCallEnded(t *testing.T) {
	g := &fakeStreams{serve: echoTarget}
	nc, err := g.dial(t.Context())
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	c, err := openHTTP(ctx, cancelingConn{nc, cancel})
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // the end of the test
	res, err := c.Query(ctx, dbquery.Query{Text: "GET /x HTTP/1.1\r\nHost: cloud\r\n\r\n"})
	require.ErrorIs(t, err, errSpent)
	assert.Equal(t, "/x", string(res.Rows[0][0].(httpAnswer).body))
}

// TestHTTPRequestCanceled: the stream of a call the client gave up closes at
// once; the next call opens another.
func TestHTTPRequestCanceled(t *testing.T) {
	a := siteAPI(t)
	synctest.Test(t, func(t *testing.T) {
		g := &fakeStreams{serve: func(s fakeStream, r *http.Request) bool {
			if r.RequestURI == "/slow" {
				_, _ = s.Read(make([]byte, 1)) // until the client closes
			}
			return echoTarget(s, r)
		}}
		cs, _ := siteServer(t, a, g.dial)
		get(t, cs, "/1")
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		_, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "http_request", Arguments: siteArgs(map[string]any{"path": "/slow"})})
		require.Error(t, err)
		get(t, cs, "/2")
		assert.Equal(t, []string{"1 GET /1", "1 GET /slow", "2 GET /2"}, g.seen())
	})
}

// repeatable are the requests an HTTP client may send again by itself, and
// one it never does.
var repeatable = map[string]map[string]any{
	"GET":             {"path": "/x"},
	"GET with a body": {"path": "/x", "body": "b"},
	"POST":            {"method": "POST", "path": "/x", "body": "b"},
	"POST with a key": {"method": "POST", "path": "/x", "body": "b", "headers": map[string]any{"Idempotency-Key": "1"}},
}

// TestHTTPRequestIdleEnd: a stream that ended between two calls got nothing
// of the second one, which goes out once on a new stream without an error.
func TestHTTPRequestIdleEnd(t *testing.T) {
	for name, args := range repeatable {
		a := siteAPI(t)
		synctest.Test(t, func(t *testing.T) {
			var closes atomic.Int32
			g := &fakeStreams{serve: echoTarget}
			cs, _ := siteServer(t, a, func(ctx context.Context) (net.Conn, error) {
				c, err := g.dial(ctx)
				return countingConn{c, &closes}, err
			})
			get(t, cs, "/1")
			_ = g.stream(1).Close() // the run was paused, the session idled, the gateway restarted
			synctest.Wait()
			assert.Equal(t, int32(1), closes.Load(), "the end of the stream closes the client's side too")
			assert.Equal(t, "/x", httpRequest(t, cs, args).Body, name)
			assert.Len(t, g.seen(), 2, name)
			assert.Len(t, g.opened, 2, name)
		})
	}
}

type countingConn struct {
	net.Conn
	closes *atomic.Int32
}

func (c countingConn) Close() error {
	c.closes.Add(1)
	return c.Conn.Close()
}

// TestHTTPRequestNeverRepeated: a warm stream that breaks once it took a
// request is an error of the call; nothing sends the request again.
func TestHTTPRequestNeverRepeated(t *testing.T) {
	for name, args := range repeatable {
		a := siteAPI(t)
		g := &fakeStreams{serve: func(s fakeStream, r *http.Request) bool { return r.RequestURI != "/x" && echoTarget(s, r) }}
		cs, _ := siteServer(t, a, g.dial)
		get(t, cs, "/1")
		msg := errText(t, callTool(t, cs, "http_request", siteArgs(args)))
		assert.Contains(t, msg, "the request may have reached the application", name)
		assert.Len(t, g.seen(), 2, name)
		assert.Len(t, g.opened, 1, name)
		get(t, cs, "/2")
		assert.Len(t, g.opened, 2, name)
	}
}

// TestHTTPRequestRunEnded: after the gateway ended the warm session of a run
// that may not go on, the next call says why.
func TestHTTPRequestRunEnded(t *testing.T) {
	a := siteAPI(t)
	synctest.Test(t, func(t *testing.T) {
		g := &fakeStreams{serve: echoTarget}
		cs, _ := siteServer(t, a, func(ctx context.Context) (net.Conn, error) {
			if len(g.opened) > 0 {
				return nil, Refusal("Agent run is not active")
			}
			return g.dial(ctx)
		})
		get(t, cs, "/1")
		_ = g.stream(1).Close()
		synctest.Wait()
		assert.Equal(t, HTTPOutput{Status: "error", Message: "Agent run is not active"}, httpRequest(t, cs, nil))
		assert.Len(t, g.seen(), 1)
	})
}
