package httpproxy

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// frontURL is the address the browser uses for the application.
const frontURL = "https://grafana.apps.example.test"

// pngHead is the start of a PNG image.
const pngHead = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"

// upstream records the requests an httptest server received.
type upstream struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []*http.Request
}

// newUpstream is a plain HTTP upstream that answers with h (200 when nil)
// and records each request.
func newUpstream(t *testing.T, h http.HandlerFunc) *upstream {
	t.Helper()
	u := &upstream{}
	u.srv = httptest.NewServer(u.handler(h))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *upstream) handler(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.got = append(u.got, r)
		u.mu.Unlock()
		if h != nil {
			h(w, r)
		}
	}
}

// last is the last request the upstream received; it fails without one.
func (u *upstream) last(t *testing.T) *http.Request {
	t.Helper()
	u.mu.Lock()
	defer u.mu.Unlock()
	require.NotEmpty(t, u.got, "the upstream was not called")
	return u.got[len(u.got)-1]
}

// calls is how many requests the upstream received.
func (u *upstream) calls() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.got)
}

// dialer records the addresses a session dialed and connects every dial to
// the listener at to, so the upstream URL keeps its *.example.test name.
type dialer struct {
	to    string
	mu    sync.Mutex
	addrs []string
}

func (d *dialer) dial(ctx context.Context, network, address string) (net.Conn, error) {
	d.mu.Lock()
	d.addrs = append(d.addrs, address)
	d.mu.Unlock()
	var nd net.Dialer
	return nd.DialContext(ctx, network, d.to)
}

// session is a session whose Dial goes to the listener of srv.
func session(srv *httptest.Server) (*gateway.Session, *dialer) {
	d := &dialer{to: srv.Listener.Addr().String()}
	return &gateway.Session{Dial: d.dial, ClientIP: netip.MustParseAddr("198.51.100.7")}, d
}

// plainUpstream is the URL of a plain upstream at the root.
func plainUpstream() *url.URL { return &url.URL{Scheme: "http", Host: "app.example.test:80"} }

// mustURL parses s.
func mustURL(t *testing.T, s string) *url.URL {
	t.Helper()
	u, err := url.Parse(s)
	require.NoError(t, err)
	return u
}

// proxyTo is a proxy for the plain upstream u at http://app.example.test:80.
func proxyTo(t *testing.T, u *upstream, cfg Config) *Proxy {
	t.Helper()
	s, _ := session(u.srv)
	cfg.Upstream = plainUpstream()
	if cfg.Guard == nil {
		cfg.Guard = freeGuard(t, s)
	}
	p, err := New(s, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, p.Close()) })
	return p
}

// do sends r through p and returns the recorded answer.
func do(p http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	return w
}

// get is a GET of path on the front, from the client address 198.51.100.7.
func get(path string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, frontURL+path, nil)
	r.RemoteAddr = "198.51.100.7:40000"
	return r
}

// testCA is a CA that signs server and client certificates for the tests.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca.example.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	return &testCA{cert: cert, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// issue is a certificate for dnsName (server) or a client certificate
// (dnsName ""), as PEM certificate and key in one value.
func (ca *testCA) issue(t *testing.T, dnsName string) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "client.example.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	if dnsName != "" {
		tpl.Subject.CommonName, tpl.DNSNames = dnsName, []string{dnsName}
		tpl.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})...)
}

// newTLSUpstream is an upstream serving the certificate of ca for
// upstream.example.test; clientCA, when set, requires a client certificate
// it signed.
func newTLSUpstream(t *testing.T, ca, clientCA *testCA) *upstream {
	t.Helper()
	certPEM := ca.issue(t, "upstream.example.test")
	pair, err := tls.X509KeyPair(certPEM, certPEM)
	require.NoError(t, err)
	u := &upstream{}
	u.srv = httptest.NewUnstartedServer(u.handler(nil))
	u.srv.TLS = &tls.Config{Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS12}
	if clientCA != nil {
		pool := x509.NewCertPool()
		pool.AddCert(clientCA.cert)
		u.srv.TLS.ClientAuth, u.srv.TLS.ClientCAs = tls.RequireAndVerifyClientCert, pool
	}
	u.srv.StartTLS()
	t.Cleanup(u.srv.Close)
	return u
}
