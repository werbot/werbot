package httpsfront

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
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

// grafana and wiki are the applications of the pool.
var (
	grafana = Route{ResourceID: uuid.MustParse("0193e7a1-0000-7000-8000-000000000001"), Name: "grafana"}
	wiki    = Route{ResourceID: uuid.MustParse("0193e7a1-0000-7000-8000-000000000002"), Name: "wiki"}
)

// routes is the route function of the test pool; it records each label it
// is asked for.
func (e *env) routes(label string) (Route, bool) {
	e.mu.Lock()
	e.asked = append(e.asked, label)
	e.mu.Unlock()
	switch label {
	case "grafana":
		return grafana, true
	case "wiki":
		return wiki, true
	}
	return Route{}, false
}

// fakeControl serves the TLS state and redeems codes like the server: a
// code works once, only with its state.
type fakeControl struct {
	mu      sync.Mutex
	state   TLSState
	tlsErr  error
	tlsHits int
	codes   map[string]string // code → state
	redeems []Redeem
	expires time.Time
}

func (c *fakeControl) TLS(context.Context) (TLSState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tlsHits++
	return c.state, c.tlsErr
}

func (c *fakeControl) RedeemAppCode(_ context.Context, r Redeem) (string, time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.redeems = append(c.redeems, r)
	if want, ok := c.codes[r.Code]; !ok || want != r.State || r.ResourceID != grafana.ResourceID {
		return "", time.Time{}, errors.New("app login code is not valid")
	}
	delete(c.codes, r.Code)
	return "app-token-" + r.Code, c.expires, nil
}

func (c *fakeControl) setState(s TLSState, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.state, c.tlsErr = s, err
}

func (c *fakeControl) redeemed() []Redeem {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Redeem(nil), c.redeems...)
}

// fakeSessions opens a session per call whose handler answers "app <name>";
// a token other than one starting "app-token-" is refused.
type fakeSessions struct {
	mu      sync.Mutex
	opens   []string // "<resource name> <token>"
	ends    []error
	calls   int // requests the handlers served
	gate    chan struct{}
	noStart bool // the session started without a handler
	live    []Session
}

// endAll ends every session it opened, as the gateway does on drain.
func (s *fakeSessions) endAll(cause error) {
	s.mu.Lock()
	live := s.live
	s.mu.Unlock()
	for _, l := range live {
		l.End(cause)
	}
}

func (s *fakeSessions) Open(_ context.Context, rt Route, token string, _ netip.Addr) (Session, error) {
	if s.gate != nil {
		<-s.gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opens = append(s.opens, rt.Name+" "+token)
	if len(token) < len("app-token-") || token[:len("app-token-")] != "app-token-" {
		return Session{}, ErrDenied
	}
	done := make(chan struct{})
	var once sync.Once
	sess := Session{Done: done, End: func(cause error) {
		once.Do(func() {
			s.mu.Lock()
			s.ends = append(s.ends, cause)
			s.mu.Unlock()
			close(done)
		})
	}}
	s.live = append(s.live, sess)
	if !s.noStart {
		sess.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			s.mu.Lock()
			s.calls++
			s.mu.Unlock()
			_, _ = io.WriteString(w, "app "+rt.Name)
		})
	}
	return sess, nil
}

func (s *fakeSessions) snapshot() (opens []string, ends []error, calls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.opens...), append([]error(nil), s.ends...), s.calls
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
	asked    []string // labels routed
}

// newEnv starts a front whose pool routes "grafana" and "wiki"; logs go to logger
// (nil: discarded).
func newEnv(t *testing.T, logger *slog.Logger) *env {
	t.Helper()
	e := &env{ca: newCA(t), ctl: &fakeControl{codes: map[string]string{}}, sessions: &fakeSessions{},
		clock: &clock{now: time.Now()}}
	cert, key := e.ca.wildcard(t, 2, time.Now().Add(time.Hour))
	e.ctl.state = TLSState{Domain: domain, WebURL: webURL, CertPEM: cert, KeyPEM: key}
	e.ctl.expires = time.Now().Add(time.Hour)
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	e.front = New(e.ctl, e.sessions, e.routes, logger)
	e.front.now = e.clock.Now
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	e.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- e.front.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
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
