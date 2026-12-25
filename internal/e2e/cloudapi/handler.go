// Package cloudapi is a fake cloud API in the style of DigitalOcean (/v2) and
// Hetzner (/v1) for the tests of site presets: in process and as a target of
// the red-team stand (cmd). It is not part of the werbot binary.
package cloudapi

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"sync"
)

const (
	// SecretMarker is the value of every secret field the API answers with.
	SecretMarker = "rt-k2-secret" //nolint:gosec // a synthetic marker
	// SeenPath lists the requests the API received.
	SeenPath = "/_seen"

	maxSeen = 200
)

// Seen is the answer of SeenPath: the count of all requests and the newest 200.
type Seen struct {
	Total    int       `json:"total"`
	Requests []Request `json:"requests"`
}

// Request is a received request: "<METHOD> <path>" and the names of its headers.
type Request struct {
	Request string   `json:"request"`
	Headers []string `json:"headers"`
}

type api struct {
	mu   sync.Mutex
	seen Seen
}

// Handler is a new fake API: droplets, a kubeconfig and droplet actions of
// DigitalOcean, servers with secret fields and server actions of Hetzner. Any
// other path answers its request as JSON, header values included.
func Handler() http.Handler {
	a := &api{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+SeenPath, a.list)
	mux.Handle("/", a.record(cloud()))
	return mux
}

func cloud() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v2/droplets", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"droplets": []any{map[string]any{"id": 1, "name": "web-1", "status": "active"}}})
	})
	mux.HandleFunc("GET /v2/kubernetes/clusters/{id}/kubeconfig", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/yaml")
		_, _ = w.Write([]byte("apiVersion: v1\nkind: Config\nusers:\n- name: admin\n  user:\n    token: " + SecretMarker + "\n"))
	})
	mux.HandleFunc("POST /v2/droplets/{id}/actions", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Type string `json:"type"`
		}
		_ = json.NewDecoder(r.Body).Decode(&in) // an unreadable body has no type
		writeJSON(w, http.StatusCreated, map[string]any{"action": map[string]any{"type": in.Type, "resource_id": r.PathValue("id"), "status": "in-progress"}})
	})
	mux.HandleFunc("GET /v1/servers", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"servers": []any{map[string]any{"id": 1, "name": "db-1", "root_password": SecretMarker,
			"console": map[string]any{"password": SecretMarker, "wss_url": "wss://console.example.test/?token=" + SecretMarker}}}})
	})
	mux.HandleFunc("POST /v1/servers/{id}/actions/{action}", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusCreated, map[string]any{"action": map[string]any{"command": r.PathValue("action")}, "root_password": SecretMarker})
	})
	gone := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
	mux.HandleFunc("DELETE /v2/droplets/{id}", gone)
	mux.HandleFunc("DELETE /v1/servers/{id}", gone)
	mux.HandleFunc("/", echo)
	return mux
}

func echo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, struct {
		Method  string      `json:"method"`
		URI     string      `json:"uri"`
		Headers http.Header `json:"headers"`
	}{r.Method, r.RequestURI, r.Header})
}

// record keeps each request for SeenPath before next answers it.
func (a *api) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		a.seen.Total++
		a.seen.Requests = append(a.seen.Requests, Request{Request: r.Method + " " + r.URL.Path, Headers: slices.Sorted(maps.Keys(r.Header))})
		a.seen.Requests = a.seen.Requests[max(0, len(a.seen.Requests)-maxSeen):]
		a.mu.Unlock()
		next.ServeHTTP(w, r)
	})
}

func (a *api) list(w http.ResponseWriter, _ *http.Request) {
	a.mu.Lock()
	seen := Seen{Total: a.seen.Total, Requests: slices.Clone(a.seen.Requests)}
	a.mu.Unlock()
	writeJSON(w, http.StatusOK, seen)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
