package connectcli

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	testToken = "secret-token"
	testPool  = "7c1f1bb0-5a0f-4a55-9d3a-0a2f3c4d5e6f"
	relayPath = "/v1/ssh/" + testPool
)

// signedIn sends testToken as Bearer over base, as the profile's client does.
type signedIn struct{ base http.RoundTripper }

func (s signedIn) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+testToken)
	return s.base.RoundTrip(r)
}

// fakeRelay stands in for the server's relay: answer serves every request, and
// the Authorization headers it saw are kept.
type fakeRelay struct {
	srv  *httptest.Server
	mu   sync.Mutex
	auth []string
}

func startRelay(t *testing.T, tlsOn bool, answer http.HandlerFunc) *fakeRelay {
	t.Helper()
	f := &fakeRelay{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.mu.Unlock()
		answer(w, r)
	})
	if tlsOn {
		f.srv = httptest.NewTLSServer(h)
	} else {
		f.srv = httptest.NewServer(h)
	}
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeRelay) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string{}, f.auth...)
}

// endpoint is a pool that only f reaches, for a client signed in at server.
func (f *fakeRelay) endpoint(server string) Endpoint {
	base := http.DefaultTransport
	if f.srv.TLS != nil {
		roots := x509.NewCertPool()
		roots.AddCert(f.srv.Certificate())
		base = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	}
	return Endpoint{RelayURL: "ws" + strings.TrimPrefix(f.srv.URL, "http") + relayPath,
		HTTPClient: RelayClient(server, &http.Client{Transport: signedIn{base}})}
}

// upgraded serves each WebSocket with serve.
func upgraded(serve func(*websocket.Conn)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if c, err := websocket.Accept(w, r, nil); err == nil {
			serve(c)
		}
	}
}

// greets writes an SSH banner line and waits for the client to leave.
func greets(c *websocket.Conn) {
	_ = c.Write(context.Background(), websocket.MessageBinary, []byte("SSH-2.0-relay\r\n"))
	_, _, _ = c.Read(context.Background())
}

// toSSHServer bridges a WebSocket to the SSH server at addr.
func toSSHServer(addr string) func(*websocket.Conn) {
	return func(c *websocket.Conn) {
		up, err := net.Dial("tcp", addr)
		if err != nil {
			_ = c.Close(websocket.StatusInternalError, "error")
			return
		}
		nc := websocket.NetConn(context.Background(), c, websocket.MessageBinary)
		go func() { _, _ = io.Copy(up, nc); _ = up.Close() }()
		_, _ = io.Copy(nc, up)
		_ = nc.Close()
	}
}

func setDialTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := dialTimeout
	dialTimeout = d
	t.Cleanup(func() { dialTimeout = old })
}
