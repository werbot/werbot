// Command httpecho is the web application of the red-team apps scenarios
// (test/targets/apps.yaml): /ws echoes WebSocket messages, /seen lists the
// request URIs it received, and any other path answers its request as
// JSON (method, URI, Host and headers, cookies included). It is not part of
// the werbot binary.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// echo is the answer of a plain request.
type echo struct {
	Method  string      `json:"method"`
	URI     string      `json:"uri"`
	Host    string      `json:"host"`
	Headers http.Header `json:"headers"`
}

// server records the URI of every request it serves.
// ponytail: the list grows for the life of the container; the stand is short-lived.
type server struct {
	mu   sync.Mutex
	seen []string
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.seen = append(s.seen, r.RequestURI)
	seen := append([]string(nil), s.seen...)
	s.mu.Unlock()
	switch r.URL.Path {
	case "/ws":
		wsEcho(w, r)
	case "/seen":
		writeJSON(w, seen)
	default:
		writeJSON(w, echo{Method: r.Method, URI: r.RequestURI, Host: r.Host, Headers: r.Header})
	}
}

// wsEcho sends every message back; Accept compares Origin with the Host it sees.
func wsEcho(w http.ResponseWriter, r *http.Request) {
	c, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = c.CloseNow() }()
	for {
		typ, b, err := c.Read(r.Context())
		if err != nil || c.Write(r.Context(), typ, b) != nil {
			return
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	flag.Parse()
	srv := &http.Server{Addr: *addr, Handler: &server{}, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
