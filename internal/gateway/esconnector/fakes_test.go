package esconnector

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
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

// denyClass denies requests of class with the Guard's default message.
func denyClass(class string) *connectortest.PDP {
	return &connectortest.PDP{Rule: func(r gateway.AccessRequest) gateway.Decision {
		return gateway.Decision{Allow: !slices.Contains(r.Classes, class), Reasons: []string{"rule:" + class}}
	}}
}
