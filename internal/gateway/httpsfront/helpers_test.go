package httpsfront

import (
	"context"
	"crypto/tls"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

const (
	domain = "apps.example.test"
	webURL = "https://werbot.example.test"
	appURL = "https://grafana." + domain
)

// grafana and wiki are the applications of the pool; api takes its token as
// a bearer token too.
var (
	grafana = Route{ResourceID: uuid.MustParse("0193e7a1-0000-7000-8000-000000000001"), Name: "grafana"}
	wiki    = Route{ResourceID: uuid.MustParse("0193e7a1-0000-7000-8000-000000000002"), Name: "wiki"}
	api     = Route{ResourceID: uuid.MustParse("0193e7a1-0000-7000-8000-000000000003"), Name: "api", Bearer: true}
)

// routes is the route function of the test pool; it records each label it
// is asked for.
func (e *env) routes(label string) (Route, error) {
	e.mu.Lock()
	e.asked = append(e.asked, label)
	unready := e.unready
	e.mu.Unlock()
	if unready {
		return Route{}, ErrNotReady
	}
	switch label {
	case "grafana":
		return grafana, nil
	case "wiki":
		return wiki, nil
	case "api":
		return api, nil
	}
	return Route{}, ErrUnknownApp
}

// clock is an injected time source.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// env is a running front on 127.0.0.1 with a fresh certificate.
type env struct {
	ca       *testCA
	ctl      *fakeControl
	sessions *fakeSessions
	clock    *clock
	front    *Front
	addr     string
	mu       sync.Mutex
	asked    []string           // labels routed
	unready  bool               // the pool has no snapshot: routes answer ErrNotReady
	stop     context.CancelFunc // ends Serve's context: new connections are refused
	stopAll  context.CancelFunc // ends its stop context: running requests are closed
	done     <-chan error       // Serve's result
}

// newEnv starts a front whose pool routes "grafana" and "wiki"; logs go to logger
// (nil: discarded).
func newEnv(t *testing.T, logger *slog.Logger) *env {
	t.Helper()
	e := &env{ca: newCA(t), ctl: &fakeControl{codes: map[string]string{}}, sessions: &fakeSessions{},
		clock: &clock{now: time.Now()}}
	e.ctl.state = e.ca.state(t, 2, time.Now().Add(time.Hour))
	e.ctl.expires = time.Now().Add(time.Hour)
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	e.front = New(e.ctl, e.sessions, e.routes, logger)
	e.front.now, e.front.certTimeout = e.clock.Now, 100*time.Millisecond
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	e.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	stop, stopAll := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- e.front.Serve(ctx, stop, ln) }()
	e.stop, e.stopAll, e.done = cancel, stopAll, done
	t.Cleanup(func() { cancel(); stopAll(); require.NoError(t, <-e.done) })
	require.Eventually(t, func() bool { return e.front.cert.Load() != nil }, 5*time.Second, time.Millisecond, "the first load")
	return e
}

// client is a browser of the front: it trusts the test CA, dials the front
// for every host and follows no redirect.
func (e *env) client() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: e.ca.pool, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", e.addr)
			},
			ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// get sends a GET of url with the header pairs k, v, … and returns the
// answer and its body; a "Host" pair sets the Host header only, the TLS
// server name stays the one of url.
func (e *env) get(t *testing.T, url string, kv ...string) (answer, string) {
	t.Helper()
	return e.do(t, http.MethodGet, url, kv...)
}

func (e *env) do(t *testing.T, method, url string, kv ...string) (answer, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, url, nil)
	require.NoError(t, err)
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i] == "Host" {
			req.Host = kv[i+1]
			continue
		}
		req.Header.Add(kv[i], kv[i+1])
	}
	resp, err := e.client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return answer{StatusCode: resp.StatusCode, Header: resp.Header, cookies: resp.Cookies()}, string(b)
}

// answer is a response of the front whose body is read and closed.
type answer struct {
	StatusCode int
	Header     http.Header
	cookies    []*http.Cookie
}

func (a answer) Cookies() []*http.Cookie { return a.cookies }

// cookieOf is the Set-Cookie of name in resp; it fails without one.
func cookieOf(t *testing.T, resp answer, name string) *http.Cookie {
	t.Helper()
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no Set-Cookie %s", name)
	return nil
}

// closedErr is a channel that gives nil.
func closedErr() <-chan error {
	c := make(chan error, 1)
	c <- nil
	return c
}
