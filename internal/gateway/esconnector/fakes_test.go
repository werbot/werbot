package esconnector

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// seen is a request the fake database got.
type seen struct {
	Method, URI, Host string
	Header            http.Header
	Body              []byte
}

// fakeES is a fake Elasticsearch: it records every request, then answers
// with handle, by default 200 {"ok":true} as Elasticsearch marks it.
type fakeES struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []seen
}

func startES(t testing.TB, handle http.HandlerFunc) *fakeES {
	t.Helper()
	if handle == nil {
		handle = func(w http.ResponseWriter, _ *http.Request) { esJSON(w, http.StatusOK, `{"ok":true}`) }
	}
	f := &fakeES{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, seen{Method: r.Method, URI: r.RequestURI, Host: r.Host, Header: r.Header.Clone(), Body: body})
		f.mu.Unlock()
		handle(w, r)
	}))
	t.Cleanup(f.Close)
	return f
}

// esJSON answers body with status as Elasticsearch does.
func esJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Elastic-Product", "Elasticsearch")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func (f *fakeES) requests() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

// memRecording keeps the querylog lines of a session.
type memRecording struct {
	mu      sync.Mutex
	entries []dbproxy.Entry
}

func (*memRecording) Output([]byte)               {}
func (*memRecording) Input([]byte)                {}
func (*memRecording) Resize(int, int)             {}
func (*memRecording) Marker(string)               {}
func (*memRecording) Close(context.Context) error { return nil }

func (m *memRecording) Event(v any) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries = append(m.entries, v.(dbproxy.Entry))
	return nil
}

func (m *memRecording) all() []dbproxy.Entry {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.entries)
}

// testPDP decides with rule (nil allows) and records every request.
type testPDP struct {
	mu   sync.Mutex
	rule func(gateway.AccessRequest) gateway.Decision
	reqs []gateway.AccessRequest
}

func (p *testPDP) Decide(r gateway.AccessRequest) gateway.Decision {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, r)
	if p.rule == nil {
		return gateway.Decision{Allow: true, Reasons: []string{"binding:b"}}
	}
	return p.rule(r)
}

func (*testPDP) Version() string { return "v1" }

func (*testPDP) QueryProfile(gateway.AccessRequest) gateway.QueryProfile {
	return gateway.QueryProfile{Rules: true}
}

func (p *testPDP) all() []gateway.AccessRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.reqs)
}

func (p *testPDP) last(t *testing.T) gateway.AccessRequest {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.NotEmpty(t, p.reqs)
	return p.reqs[len(p.reqs)-1]
}

// denyClass denies requests of class with the Guard's default message.
func denyClass(class string) *testPDP {
	return &testPDP{rule: func(r gateway.AccessRequest) gateway.Decision {
		return gateway.Decision{Allow: !slices.Contains(r.Classes, class), Reasons: []string{"rule:" + class}}
	}}
}
