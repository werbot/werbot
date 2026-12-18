package httpsfront

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testCA signs the wildcard certificates of the tests.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "ca.example.test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour), IsCA: true,
		BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	require.NoError(t, err)
	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// wildcard is a *.apps.example.test certificate and its key in PEM, valid
// until notAfter, with serial.
func (ca *testCA) wildcard(t *testing.T, serial int64, notAfter time.Time) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: "*." + domain},
		DNSNames: []string{"*." + domain}, NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: notAfter,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &key.PublicKey, ca.key)
	require.NoError(t, err)
	kder, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kder})
}

// handshake connects to the front with the SNI of grafana and returns the
// state of the connection.
func (e *env) handshake(t *testing.T) (tls.ConnectionState, error) {
	t.Helper()
	d := tls.Dialer{Config: &tls.Config{ServerName: "grafana." + domain, RootCAs: e.ca.pool, NextProtos: []string{"h2", "http/1.1"}, MinVersion: tls.VersionTLS12}}
	c, err := d.DialContext(t.Context(), "tcp", e.addr)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer c.Close()
	return c.(*tls.Conn).ConnectionState(), nil
}

func TestTLSCertFromServer(t *testing.T) {
	e := newEnv(t, nil)
	cs, err := e.handshake(t)
	require.NoError(t, err)
	assert.Equal(t, "h2", cs.NegotiatedProtocol)
	assert.EqualValues(t, 2, cs.PeerCertificates[0].SerialNumber.Int64())
	assert.GreaterOrEqual(t, cs.Version, uint16(tls.VersionTLS12))
	for _, v := range []uint16{tls.VersionTLS12, tls.VersionTLS11} {
		d := tls.Dialer{Config: &tls.Config{ServerName: "grafana." + domain, RootCAs: e.ca.pool, MinVersion: tls.VersionTLS10, MaxVersion: v}} //nolint:gosec // a client below TLS 1.2 is the case under test
		c, err := d.DialContext(t.Context(), "tcp", e.addr)
		if v == tls.VersionTLS12 {
			require.NoError(t, err, "positive control: the same client at TLS 1.2")
			_ = c.Close()
			continue
		}
		require.Error(t, err, "TLS below 1.2 is refused")
	}

	// a certificate changed on the server is served after the next refresh
	cert, key := e.ca.wildcard(t, 3, time.Now().Add(time.Hour))
	e.ctl.setState(TLSState{Domain: domain, WebURL: webURL, CertPEM: cert, KeyPEM: key}, nil)
	e.clock.add(CertRefresh - time.Second)
	cs, err = e.handshake(t)
	require.NoError(t, err)
	assert.EqualValues(t, 2, cs.PeerCertificates[0].SerialNumber.Int64(), "before the refresh period")
	e.clock.add(time.Second)
	cs, err = e.handshake(t)
	require.NoError(t, err)
	assert.EqualValues(t, 3, cs.PeerCertificates[0].SerialNumber.Int64(), "within one refresh period")

	// a failed load keeps the previous certificate
	e.ctl.setState(TLSState{}, errors.New("server unreachable"))
	e.clock.add(CertRefresh)
	cs, err = e.handshake(t)
	require.NoError(t, err)
	assert.EqualValues(t, 3, cs.PeerCertificates[0].SerialNumber.Int64())

	// an expired certificate is served, and the client's verification fails
	cert, key = e.ca.wildcard(t, 4, time.Now().Add(-time.Minute))
	e.ctl.setState(TLSState{Domain: domain, WebURL: webURL, CertPEM: cert, KeyPEM: key}, nil)
	e.clock.add(CertRefresh)
	_, err = e.handshake(t)
	var invalid *tls.CertificateVerificationError
	require.ErrorAs(t, err, &invalid)
}

func TestTLSWithoutCertificate(t *testing.T) {
	ctl := &fakeControl{tlsErr: errors.New("apps domain is not configured")}
	f := New(ctl, &fakeSessions{}, func(string) (Route, bool) { return Route{}, false }, slog.New(slog.DiscardHandler))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	done := make(chan error, 1)
	go func() { done <- f.Serve(ctx, ln) }()
	defer func() { cancel(); require.NoError(t, <-done) }()
	e := &env{ca: newCA(t), addr: ln.Addr().String()}
	_, err = e.handshake(t)
	require.Error(t, err, "no certificate: the handshake fails")
}

// syncBuffer collects log output written from the server's goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// TestTLSKeyNeverLogged: the pool key appears in no log line and no error,
// when its certificate loads, when it does not pair with the certificate and
// when a handshake fails.
func TestTLSKeyNeverLogged(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	e := newEnv(t, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	key := e.ctl.state.KeyPEM
	_, err := e.handshake(t)
	require.NoError(t, err, "positive control: the pair loads")

	_, otherKey := e.ca.wildcard(t, 9, time.Now().Add(time.Hour))
	e.ctl.setState(TLSState{Domain: domain, WebURL: webURL, CertPEM: e.ctl.state.CertPEM, KeyPEM: otherKey}, nil)
	e.clock.add(CertRefresh)
	_, err = e.handshake(t)
	require.NoError(t, err, "a key that does not pair keeps the previous certificate")
	_, parseErr := parseState(TLSState{Domain: domain, CertPEM: e.ctl.state.CertPEM, KeyPEM: otherKey})
	require.Error(t, parseErr)
	_, keyAsCertErr := parseState(TLSState{Domain: domain, CertPEM: key, KeyPEM: key})
	require.Error(t, keyAsCertErr)

	_, handshakeErr := (&env{ca: newCA(t), addr: e.addr}).handshake(t)
	require.Error(t, handshakeErr, "a client that does not trust the CA")

	require.Contains(t, logs.String(), "certificate", "the failed load is logged")
	for _, k := range [][]byte{key, otherKey} {
		body := pemBody(k)
		assert.NotContains(t, logs.String(), body)
		for _, err := range []error{parseErr, keyAsCertErr, handshakeErr} {
			assert.NotContains(t, err.Error(), body)
		}
	}
}

// pemBody is the first base64 line of a PEM block.
func pemBody(p []byte) string {
	lines := bytes.Split(p, []byte("\n"))
	return string(lines[1])
}
