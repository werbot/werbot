// Package kubetest is a fake API server on loopback for the tests of
// kubeproxy: it authenticates its client and reads the impersonation headers as
// kube-apiserver does, and keeps what it saw. It is for _test.go files only.
package kubetest

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// Options configure a Server.
type Options struct {
	Token string // the bearer token it accepts (SetToken); "": client certificates of its CA only
	HTTP1 bool   // it speaks no HTTP/2
	// Routes answer the paths of their http.ServeMux patterns in place of the
	// default answers.
	Routes map[string]http.HandlerFunc
}

// Seen is one request the server got, and whom it acts as.
type Seen struct {
	Method, Path, Query, Proto string
	Header                     http.Header
	Trailer                    http.Header
	Client                     string // the common name of the client certificate
	User, UID                  string
	Groups                     []string
	Extra                      map[string][]string
	Body                       string
}

// Server is the fake.
type Server struct {
	URL *url.URL
	CA  *CA

	mux    *http.ServeMux
	chunks chan []byte // of the running stream; Send, EndStream
	mu     sync.Mutex
	token  string
	seen   []Seen
	conns  int // made
	open   int // not closed yet
	srv    *httptest.Server
}

// New is a running server; it closes with the test.
func New(t testing.TB, o Options) *Server {
	t.Helper()
	s := &Server{CA: NewCA(t), mux: http.NewServeMux(), chunks: make(chan []byte), token: o.Token}
	certPEM, keyPEM := s.CA.Issue(t, "kube-apiserver", net.IPv4(127, 0, 0, 1), net.IPv6loopback) // httptest takes either
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	s.routes(o.Routes)
	s.srv = httptest.NewUnstartedServer(s)
	s.srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12,
		ClientAuth: tls.VerifyClientCertIfGiven, ClientCAs: s.CA.pool()}
	s.srv.EnableHTTP2 = !o.HTTP1
	s.srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch st {
		case http.StateNew:
			s.conns++
			s.open++
		case http.StateClosed:
			s.open--
		}
	}
	s.srv.StartTLS()
	t.Cleanup(s.Close)
	s.URL, err = url.Parse(s.srv.URL)
	require.NoError(t, err)
	return s
}

// Close ends the server with every request it still answers.
func (s *Server) Close() {
	s.srv.CloseClientConnections()
	s.srv.Close()
}

// SetToken makes token the only one the server accepts.
func (s *Server) SetToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.token = token
}

// Requests are the requests that signed in, in the order they came.
func (s *Server) Requests() []Seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.seen)
}

// Conns is how many connections were made to the server.
func (s *Server) Conns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

// Open is how many connections to the server are not closed.
func (s *Server) Open() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open
}

// ServeHTTP answers r once its client signed in.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	client, ok := s.client(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Unauthorized","code":401}`)
		return
	}
	body, _ := io.ReadAll(r.Body)                // a client that left: what came is kept
	r.Body = io.NopCloser(bytes.NewReader(body)) // for the routes
	seen := Seen{Method: r.Method, Path: r.URL.EscapedPath(), Query: r.URL.RawQuery, Proto: r.Proto, Header: r.Header.Clone(),
		Trailer: r.Trailer.Clone(), Client: client, Body: string(body)}
	seen.impersonation(r.Header)
	s.mu.Lock()
	s.seen = append(s.seen, seen)
	s.mu.Unlock()
	s.mux.ServeHTTP(w, r)
}

// client is the common name of the client certificate of r, "" for one that
// has the token; false for one without either.
func (s *Server) client(r *http.Request) (string, bool) {
	if len(r.TLS.PeerCertificates) > 0 {
		return r.TLS.PeerCertificates[0].Subject.CommonName, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return "", s.token != "" && r.Header.Get("Authorization") == "Bearer "+s.token
}

// impersonation reads the identity headers as the filter of kube-apiserver
// does: the name of an extra key in lower case, then percent-decoded.
func (s *Seen) impersonation(h http.Header) {
	const extra = "impersonate-extra-"
	s.User, s.UID, s.Groups, s.Extra = h.Get("Impersonate-User"), h.Get("Impersonate-Uid"), h["Impersonate-Group"], map[string][]string{}
	for name, vs := range h {
		key, ok := strings.CutPrefix(strings.ToLower(name), extra)
		if !ok {
			continue
		}
		if k, err := url.PathUnescape(key); err == nil {
			key = k
		}
		s.Extra[key] = append(s.Extra[key], vs...)
	}
}
