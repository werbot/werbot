package kubetest

import (
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
)

// ListSize is the length of the list of pods.
const ListSize = 4 << 10

// routes are the answers of the server: a list of pods or their watch, the log
// of a pod, and a Status for any other path; own replace them.
func (s *Server) routes(own map[string]http.HandlerFunc) {
	routes := map[string]http.HandlerFunc{
		"/": func(w http.ResponseWriter, _ *http.Request) {
			writeJSON(w, http.StatusOK, `{"kind":"Status","apiVersion":"v1","status":"Success"}`)
		},
		"GET /api/v1/namespaces/{ns}/pods":           s.pods,
		"GET /api/v1/namespaces/{ns}/pods/{pod}/log": s.log,
	}
	maps.Copy(routes, own)
	for pattern, h := range routes {
		s.mux.HandleFunc(pattern, h)
	}
}

func (s *Server) pods(w http.ResponseWriter, r *http.Request) {
	switch {
	case !r.URL.Query().Has("watch"):
		const head, tail = `{"kind":"PodList","apiVersion":"v1","items":[],"metadata":{"continue":"`, `"}}`
		writeJSON(w, http.StatusOK, head+strings.Repeat("x", ListSize-len(head)-len(tail))+tail)
	case strings.Contains(r.Header.Get("Accept"), "protobuf"):
		s.stream(w, r, "application/vnd.kubernetes.protobuf;stream=watch")
	default:
		s.stream(w, r, "application/json")
	}
}

func (s *Server) log(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Has("follow") {
		s.stream(w, r, "text/plain")
		return
	}
	w.Header().Set("Content-Type", "text/plain")
	_, _ = io.WriteString(w, "one line\n")
}

// stream answers r with the chunks of Send until EndStream or until the client
// leaves.
func (s *Server) stream(w http.ResponseWriter, r *http.Request, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(http.StatusOK)
	for {
		_ = http.NewResponseController(w).Flush() // a client that left ends the request below
		select {
		case b := <-s.chunks:
			if b == nil {
				return
			}
			_, _ = w.Write(b)
		case <-r.Context().Done():
			return
		}
	}
}

// Send gives the running watch or log b; the server took the chunk before then.
func (s *Server) Send(t testing.TB, b []byte) {
	t.Helper()
	select {
	case s.chunks <- b:
	case <-time.After(10 * time.Second):
		t.Fatal("kubetest: no watch or log takes the chunk")
	}
}

// EndStream ends the running watch or log.
func (s *Server) EndStream(t testing.TB) {
	t.Helper()
	s.Send(t, nil)
}

func writeJSON(w http.ResponseWriter, code int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}
