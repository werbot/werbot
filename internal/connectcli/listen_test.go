package connectcli

import (
	"context"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// echoListener serves spec on 127.0.0.1:0 with an echo per accepted connection
// and records the reasons given to OnReject.
type echoListener struct {
	ln   net.Listener
	addr string // host:port of the listener
	mu   sync.Mutex
	why  []string
}

func startEcho(t *testing.T, spec ListenSpec) *echoListener {
	t.Helper()
	e := &echoListener{}
	if spec.Network == "" {
		spec.Network, spec.Addr = "tcp", "127.0.0.1:0"
	}
	spec.OnReject = func(r string) { e.mu.Lock(); e.why = append(e.why, r); e.mu.Unlock() }
	ln, err := Listen(t.Context(), spec)
	require.NoError(t, err)
	e.ln, e.addr = ln, ln.Addr().String()
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Go(func() { _, _ = io.Copy(c, c); _ = c.Close() })
		}
	})
	t.Cleanup(func() { _ = ln.Close(); wg.Wait() })
	return e
}

func (e *echoListener) reasons() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.why...)
}

func (e *echoListener) dial(t *testing.T) net.Conn {
	t.Helper()
	c, err := net.Dial(e.ln.Addr().Network(), e.addr)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	return c
}

// send writes raw on a new connection, half-closes it and returns all it
// reads. Write errors are ignored: a refused connection may be closed first.
func (e *echoListener) send(t *testing.T, raw string) string {
	t.Helper()
	c := e.dial(t)
	_, _ = io.WriteString(c, raw)
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
	got, _ := io.ReadAll(c)
	return string(got)
}

// dialRefused expects a new connection to addr to fail.
func dialRefused(t *testing.T, addr, msg string) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err == nil {
		_ = c.Close()
	}
	assert.Error(t, err, msg)
}

// closedAtOnce dials and expects the connection closed without a byte.
func (e *echoListener) closedAtOnce(t *testing.T) {
	t.Helper()
	n, err := e.dial(t).Read(make([]byte, 1))
	assert.Zero(t, n)
	assert.Error(t, err)
}

// request is an HTTP/1.1 request line and headers for host with extra header lines.
func request(host string, extra ...string) string {
	return "GET /api HTTP/1.1\r\nHost: " + host + "\r\n" + strings.Join(extra, "") + "\r\n"
}

const testSessionToken = "wls_0123456789abcdefghijklmnopqrstuvwxyzABCDEFG"

var refused = "HTTP/1.1 403 Forbidden\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: 36\r\nConnection: close\r\n\r\nwerbot: invalid local session token\n"

// A first request with the token in X-Werbot-Session passes with its body and
// the next keep-alive request unchanged; a first request without it or with
// another value gets 403 and the connection closes.
func TestListenHTTPToken(t *testing.T) {
	e := startEcho(t, ListenSpec{Token: testSessionToken})
	c := e.dial(t)
	first := "POST /api HTTP/1.1\r\nHost: " + e.addr + "\r\nX-Werbot-Session: " + testSessionToken + "\r\nContent-Length: 4\r\n\r\nbody"
	second := request(e.addr) // only the first request of a connection is checked
	for _, msg := range []string{first, second} {
		_, err := io.WriteString(c, msg)
		require.NoError(t, err)
		got := make([]byte, len(msg))
		_, err = io.ReadFull(c, got)
		require.NoError(t, err)
		assert.Equal(t, msg, string(got), "the bytes reach the target as they were sent")
	}
	assert.Empty(t, e.reasons())

	assert.Equal(t, refused, e.send(t, request(e.addr)))
	assert.Equal(t, refused, e.send(t, request(e.addr, SessionHeader+": wls_other\r\n")))
	assert.Equal(t, refused, e.send(t, "not http\r\n\r\n"))
	assert.Equal(t, []string{"invalid session token", "invalid session token", "not an http/1 request"}, e.reasons())
	for _, r := range e.reasons() {
		assert.NotContains(t, r, testSessionToken)
	}
}

// Authorization: Bearer <token> passes like X-Werbot-Session; another Bearer
// value, Basic and the bare token are refused.
func TestListenBearerToken(t *testing.T) {
	e := startEcho(t, ListenSpec{Token: testSessionToken})
	for _, h := range []string{"Bearer " + testSessionToken, "bearer " + testSessionToken} {
		ok := request(e.addr, "Authorization: "+h+"\r\n")
		assert.Equal(t, ok, e.send(t, ok), h)
	}
	for _, h := range []string{"Bearer wls_other", "Basic " + testSessionToken, testSessionToken, "Bearer"} {
		assert.Equal(t, refused, e.send(t, request(e.addr, "Authorization: "+h+"\r\n")), h)
	}
}

// Host must be the listener's port on 127.0.0.1, localhost or [::1].
func TestListenHostCheck(t *testing.T) {
	e := startEcho(t, ListenSpec{Token: testSessionToken})
	_, port, _ := net.SplitHostPort(e.addr)
	tok := SessionHeader + ": " + testSessionToken + "\r\n"
	for _, h := range []string{"127.0.0.1:" + port, "localhost:" + port, "[::1]:" + port} {
		ok := request(h, tok)
		assert.Equal(t, ok, e.send(t, ok), h)
	}
	p, _ := strconv.Atoi(port)
	other := strconv.Itoa(p + 1)
	for _, h := range []string{"app.example.test:" + port, "127.0.0.1:" + other, "127.0.0.1", "localhost"} {
		assert.Equal(t, refused, e.send(t, request(h, tok)), h)
	}
	assert.Equal(t, refused, e.send(t, "GET /api HTTP/1.0\r\n"+tok+"\r\n"), "no Host")
	assert.Equal(t, refused, e.send(t, "GET http://app.example.test/ HTTP/1.1\r\nHost: "+e.addr+"\r\n"+tok+"\r\n"), "absolute URL host")
	assert.Equal(t, refused, e.send(t, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"), "HTTP/2 prior knowledge")
	assert.Equal(t, refused, e.send(t, "GET /api HTTP/2.0\r\nHost: "+e.addr+"\r\n"+tok+"\r\n"), "HTTP/2 request line")
	assert.Contains(t, e.reasons(), "foreign host")
	assert.Contains(t, e.reasons(), "not an http/1 request")
}

// Origin, when present, must be the same http origin as the request's Host.
func TestListenOriginCheck(t *testing.T) {
	e := startEcho(t, ListenSpec{Token: testSessionToken})
	tok := SessionHeader + ": " + testSessionToken + "\r\n"
	for _, o := range []string{"", "Origin: http://" + e.addr + "\r\n"} {
		ok := request(e.addr, tok, o)
		assert.Equal(t, ok, e.send(t, ok), o)
	}
	for _, o := range []string{"https://app.example.test", "null", "https://" + e.addr, "http://localhost:1"} {
		assert.Equal(t, refused, e.send(t, request(e.addr, tok, "Origin: "+o+"\r\n")), o)
	}
	two := request(e.addr, tok, "Origin: http://"+e.addr+"\r\n", "Origin: https://app.example.test\r\n")
	assert.Equal(t, refused, e.send(t, two), "two origins")
	assert.Equal(t, "foreign origin", e.reasons()[0])
}

// The first request header is read up to 64 KiB: a longer one is refused,
// one just below passes.
func TestListenHeaderCap(t *testing.T) {
	e := startEcho(t, ListenSpec{Token: testSessionToken})
	tok := SessionHeader + ": " + testSessionToken + "\r\n"
	ok := request(e.addr, tok, "X-Pad: "+strings.Repeat("a", 60<<10)+"\r\n")
	assert.Equal(t, ok, e.send(t, ok))
	big := request(e.addr, tok, "X-Pad: "+strings.Repeat("a", 64<<10)+"\r\n")
	assert.NotEqual(t, big, e.send(t, big), "never passed on")
	assert.Equal(t, []string{"not an http/1 request"}, e.reasons())
}

// useHeaderTimeout shortens the wait for the first request header.
func useHeaderTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := headerTimeout
	headerTimeout = d
	t.Cleanup(func() { headerTimeout = prev })
}

// A client that sends nothing is closed when the header wait ends, without
// an answer or a report.
func TestListenHeaderTimeout(t *testing.T) {
	useHeaderTimeout(t, 50*time.Millisecond)
	e := startEcho(t, ListenSpec{Token: testSessionToken})
	c := e.dial(t)
	start := time.Now()
	n, err := c.Read(make([]byte, 1))
	assert.Zero(t, n)
	assert.Error(t, err)
	assert.Less(t, time.Since(start), 3*time.Second)
	assert.Empty(t, e.reasons())

	ok := request(e.addr, SessionHeader+": "+testSessionToken+"\r\n") // the deadline ends with the check
	c = e.dial(t)
	_, err = io.WriteString(c, ok)
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond) // past the header wait: the connection stays open
	_, err = io.WriteString(c, ok)
	require.NoError(t, err)
	got := make([]byte, 2*len(ok))
	_, err = io.ReadFull(c, got)
	require.NoError(t, err)
	assert.Equal(t, ok+ok, string(got))
}

// With Once the listener closes after the first accepted connection; a
// connection refused by the token check does not use it up.
func TestListenOnce(t *testing.T) {
	e := startEcho(t, ListenSpec{Once: true})
	echoPing(t, e.dial(t), "ping")
	dialRefused(t, e.addr, "the second connection is refused")

	e = startEcho(t, ListenSpec{Token: testSessionToken, Once: true})
	assert.Equal(t, refused, e.send(t, request(e.addr)))
	ok := request(e.addr, SessionHeader+": "+testSessionToken+"\r\n")
	assert.Equal(t, ok, e.send(t, ok))
	dialRefused(t, e.addr, "the connection after the first accepted one is refused")
}

// usePeerUID replaces the peer uid lookup for the test.
func usePeerUID(t *testing.T, f func(net.Conn) (int, error)) {
	t.Helper()
	prev := peerUID
	peerUID = f
	t.Cleanup(func() { peerUID = prev })
}

// noUID makes the fake peer uid lookup fail.
const noUID = math.MinInt64

// fakePeer makes the peer uid lookup return the uid it holds (at first this
// process's uid), or an error while it holds noUID.
func fakePeer(t *testing.T) *atomic.Int64 {
	t.Helper()
	var uid atomic.Int64
	uid.Store(int64(os.Getuid()))
	usePeerUID(t, func(net.Conn) (int, error) {
		if u := uid.Load(); u != noUID {
			return int(u), nil
		}
		return 0, context.Canceled
	})
	return &uid
}

// A connection from another uid is closed and reported; the same uid passes.
func TestPeerUIDMismatch(t *testing.T) {
	uid := fakePeer(t)
	e := startEcho(t, ListenSpec{})
	echoPing(t, e.dial(t), "ping")
	assert.Empty(t, e.reasons())

	uid.Store(4242)
	e.closedAtOnce(t)
	assert.Equal(t, []string{"peer uid 4242"}, e.reasons())

	uid.Store(noUID)
	e.closedAtOnce(t)
	assert.Equal(t, []string{"peer uid 4242", "peer uid unknown"}, e.reasons())
}

func TestNewToken(t *testing.T) {
	a, b := NewToken(), NewToken()
	assert.Regexp(t, `^wls_[A-Za-z0-9_-]{43}$`, a)
	assert.Len(t, a, 47)
	assert.NotEqual(t, a, b)
}
