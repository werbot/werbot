package siteconnector

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/connector/site"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// marker is the session credential; no log line, error or answer may carry it.
const marker = "werbot-site-secret-marker-7d2e"

// basicSecret is a basic credential whose password is the marker.
func basicSecret() gateway.Secret {
	return gateway.Secret{Kind: string(connector.CredentialBasic), Value: []byte(`{"username":"app","password":"` + marker + `"}`)}
}

// env is a session of the connector over an httptest upstream: every dial
// goes to the upstream's listener, whatever host the config names.
type env struct {
	up    *httptest.Server
	mu    sync.Mutex
	got   []*http.Request
	dials int
	rec   *connectortest.MemRecording
	s     *gateway.Session
}

func newEnv(t *testing.T, edit func(*sitev1.Config), h http.HandlerFunc) *env {
	t.Helper()
	e := &env{rec: &connectortest.MemRecording{}}
	e.up = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.got = append(e.got, r)
		e.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		_, _ = io.WriteString(w, "pong")
	}))
	t.Cleanup(e.up.Close)
	cfg := &sitev1.Config{Upstream: "http://app.example.test:80"}
	if edit != nil {
		edit(cfg)
	}
	raw, err := protojson.Marshal(cfg)
	require.NoError(t, err)
	e.s = &gateway.Session{
		ID: uuid.New(), Kind: gateway.KindStream, Front: "ssh", User: gateway.User{ID: uuid.New(), Login: "alice"},
		Resource: gateway.Resource{ID: uuid.New(), Name: "app", Type: site.TypeName, Config: raw}, Secret: basicSecret(),
		ClientIP: netip.MustParseAddr("192.0.2.1"), Recording: e.rec,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			e.mu.Lock()
			e.dials++
			e.mu.Unlock()
			var d net.Dialer
			return d.DialContext(ctx, network, e.up.Listener.Addr().String())
		},
	}
	return e
}

func (e *env) requests() []*http.Request {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*http.Request(nil), e.got...)
}

// logs captures slog.Default for the test.
func logs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var b lockedBuf
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &b.Buffer
}

type lockedBuf struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *lockedBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

// The connector is what the pipeline tests assume of the type: http and
// stream kinds as on the server, a TargetDialer (the embedded gateway checks
// the upstream before StartSession), an HTTPConnector, and marked FiltersOutput
// (a site under a PII rule opens; the proxy filters its answers).
func TestSiteConnectorTraits(t *testing.T) {
	c := New()
	assert.Equal(t, "site", c.Type())
	assert.Equal(t, []gateway.Kind{gateway.KindHTTP, gateway.KindStream}, c.Kinds())
	typ, ok := connector.Lookup("site")
	require.True(t, ok)
	assert.Equal(t, typ.Kinds, c.Kinds(), "kinds match the server type")
	// Every optional interface the pipeline type-asserts, present or not: the
	// pipeline tests run on a double with exactly these traits (site_open_test.go
	// in internal/gateway), so a change here fails until the double follows.
	var gc gateway.Connector = c
	traits := map[string]bool{
		"TargetDialer":    asserts[gateway.TargetDialer](gc),
		"HTTPConnector":   asserts[gateway.HTTPConnector](gc),
		"FiltersOutput":   asserts[gateway.FiltersOutput](gc),
		"GateNotifier":    asserts[gateway.GateNotifier](gc),
		"PreSession":      asserts[gateway.PreSession](gc),
		"ConsoleServer":   asserts[gateway.ConsoleServer](gc),
		"Warmer":          asserts[gateway.Warmer](gc),
		"Prober":          asserts[gateway.Prober](gc),
		"ReadonlyChecker": asserts[gateway.ReadonlyChecker](gc),
		"Transport":       asserts[interface{ Transport() string }](gc),
	}
	assert.Equal(t, map[string]bool{
		"TargetDialer": true, "HTTPConnector": true, "FiltersOutput": true, "GateNotifier": false, "PreSession": false,
		"ConsoleServer": false, "Warmer": false, "Prober": false, "ReadonlyChecker": false, "Transport": false,
	}, traits)
	got, ok := gateway.LookupConnector("site")
	require.True(t, ok, "registered at import")
	assert.IsType(t, c, got)
}

// The marker holds: the proxy gets the session's output filter.
func TestSiteAnswerFiltered(t *testing.T) {
	assert.Equal(t, "pong", serve(t, newEnv(t, nil, nil), gateway.SessionHooks{}, http.MethodGet, "/").Body.String())
	h := gateway.SessionHooks{Filter: gateway.NewFilter(starFilter{})}
	assert.Equal(t, "****", serve(t, newEnv(t, nil, nil), h, http.MethodGet, "/").Body.String())
}

// starFilter hides every cell.
type starFilter struct{}

func (starFilter) Stream(io.Writer) io.WriteCloser { panic("not a stream") }
func (starFilter) Cell(_ string, v []byte) []byte  { return bytes.Repeat([]byte("*"), len(v)) }
func (starFilter) JSON(v []byte) ([]byte, error)   { return v, nil }

func asserts[T any](c gateway.Connector) bool { _, ok := c.(T); return ok }

func TestSiteConnectorStream(t *testing.T) {
	e := newEnv(t, nil, nil)
	srv, cli := net.Pipe()
	e.s.Stream = srv
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- New().Serve(ctx, e.s) }()

	hc := &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return cli, nil }, MaxConnsPerHost: 1,
	}}
	for range 2 { // keep-alive: both requests on the one connection
		res, err := hc.Get("http://front.example.test/api/ping?x=1")
		require.NoError(t, err)
		b, _ := io.ReadAll(res.Body)
		_ = res.Body.Close()
		assert.Equal(t, "pong", string(b))
	}
	reqs := e.requests()
	require.Len(t, reqs, 2)
	for _, r := range reqs {
		assert.Equal(t, "app.example.test", r.Host, "the upstream host, without its default port")
		assert.True(t, strings.HasPrefix(r.Header.Get("Authorization"), "Basic "), "the credential is injected")
	}
	require.NoError(t, cli.Close())
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not end when the client closed")
	}
	entries := e.rec.Entries() // the proxy was closed: its lines are written
	require.Len(t, entries, 2)
	for _, en := range entries {
		assert.Equal(t, "GET /api/ping", en.Text)
		assert.Equal(t, http.StatusOK, en.Status)
		assert.NotContains(t, en.Query, "1", "query values are masked")
	}
	assert.Equal(t, 1, e.dialCount(), "one upstream connection, reused, and only through Session.Dial")
}

func (e *env) dialCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.dials
}

// Cancel ends both kinds within a second and the proxy's log is complete by then;
// the credential is in no error, answer or log line; an unreachable upstream is
// the gateway's 502.
func TestSiteConnectorLifecycle(t *testing.T) {
	log := logs(t)

	t.Run("http", func(t *testing.T) {
		e := newEnv(t, nil, nil)
		e.s.Kind = gateway.KindHTTP
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		hd, err := New().Handler(ctx, e.s)
		require.NoError(t, err)
		served := make(chan error, 1)
		go func() { served <- New().Serve(ctx, e.s) }()

		w := httptest.NewRecorder()
		hd.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://app.apps.example.test/", nil))
		require.Equal(t, http.StatusOK, w.Code)

		select {
		case <-served:
			t.Fatal("Serve of an http session ended before the session did")
		case <-time.After(50 * time.Millisecond):
		}
		cancel()
		select {
		case err := <-served:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("Serve did not return within 1s of the cancel")
		}
		require.NoError(t, hd.(io.Closer).Close())
		assert.Equal(t, 1, e.rec.Len(), "the request is in the recording")
	})
	t.Run("stream", func(t *testing.T) {
		e := newEnv(t, nil, nil)
		srv, cli := net.Pipe()
		defer cli.Close() //nolint:errcheck // test pipe
		e.s.Stream = srv
		ctx, cancel := context.WithCancel(t.Context())
		served := make(chan error, 1)
		go func() { served <- New().Serve(ctx, e.s) }()
		cancel()
		select {
		case err := <-served:
			require.NoError(t, err)
		case <-time.After(time.Second):
			t.Fatal("Serve did not return within 1s of the cancel")
		}
	})
	t.Run("unreachable upstream", func(t *testing.T) {
		e := newEnv(t, nil, nil)
		e.s.Dial = func(context.Context, string, string) (net.Conn, error) {
			return nil, errors.New("dial " + marker)
		}
		hd, err := New().Handler(t.Context(), e.s)
		require.NoError(t, err)
		w := httptest.NewRecorder()
		hd.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://app.apps.example.test/", nil))
		assert.Equal(t, http.StatusBadGateway, w.Code)
		assert.NotContains(t, w.Body.String(), marker)
		require.NoError(t, hd.(io.Closer).Close())
		for _, en := range e.rec.Entries() {
			assert.NotContains(t, en.Error+en.Text+en.Body, marker)
		}
	})
	assert.NotContains(t, log.String(), marker, "the credential reaches no log")
	assert.NotContains(t, log.String(), "Basic ")
}

// A broken resource config fails the session with an error that names no
// credential.
func TestSiteConnectorBadConfig(t *testing.T) {
	e := newEnv(t, nil, nil)
	e.s.Resource.Config = []byte(`{"upstream":"ftp://x"}`)
	_, err := New().Handler(t.Context(), e.s)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), marker)
	e.s.Resource.Config = []byte(`{`)
	_, err = New().Handler(t.Context(), e.s)
	require.Error(t, err)
}
