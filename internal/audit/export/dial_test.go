package export

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testCA is a certificate authority generated for one test.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  string
}

func newCA(t *testing.T) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "werbot test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return &testCA{cert: cert, key: key, pem: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))}
}

// issue returns a leaf for localhost, 127.0.0.1, ::1 and sink.werbot.test,
// and its certificate and key as one PEM.
func (ca *testCA) issue(t *testing.T, usage x509.ExtKeyUsage) (tls.Certificate, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "werbot test leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		DNSNames:     []string{"localhost", "sink.werbot.test"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1), net.IPv6loopback},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	both := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...)
	cert, err := tls.X509KeyPair(both, both)
	if err != nil {
		t.Fatal(err)
	}
	return cert, string(both)
}

// resolveTo makes every DNS name resolve to the IPv4 address ip (and no
// IPv6 address) until the test ends. The test must not run in parallel.
func resolveTo(t *testing.T, ip netip.Addr) {
	old := net.DefaultResolver
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(context.Context, string, string) (net.Conn, error) {
		c, s := net.Pipe()
		go answerDNS(s, ip)
		return c, nil
	}}
	t.Cleanup(func() { net.DefaultResolver = old })
}

// answerDNS answers one DNS-over-TCP query: an A query gets ip, any other
// type an empty answer.
func answerDNS(c net.Conn, ip netip.Addr) {
	defer c.Close()
	var n [2]byte
	if _, err := io.ReadFull(c, n[:]); err != nil {
		return
	}
	q := make([]byte, binary.BigEndian.Uint16(n[:]))
	if _, err := io.ReadFull(c, q); err != nil {
		return
	}
	end := 12
	for q[end] != 0 {
		end += int(q[end]) + 1
	}
	end += 5 // root label, type, class
	resp := append([]byte{q[0], q[1], 0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0}, q[12:end]...)
	if binary.BigEndian.Uint16(q[end-4:]) == 1 {
		resp[7] = 1
		resp = append(resp, 0xc0, 12, 0, 1, 0, 1, 0, 0, 0, 60, 0, 4)
		resp = append(resp, ip.AsSlice()...)
	}
	_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(resp))), resp...)) //nolint:gosec // a DNS answer here is under 100 bytes
}

func TestSinkDialRefusesSpecial(t *testing.T) {
	for _, host := range []string{"169.254.169.254", "[fe80::1]", "0.0.0.0", "224.0.0.1", "[ff02::1]", "[::]"} {
		for _, cfg := range []SinkConfig{
			{Kind: "webhook", Config: Config{URL: "https://" + host + ":443/"}, Secret: Secret{Current: NewWebhookSecret()}},
			{Kind: "otlp", Config: Config{URL: "https://" + host + ":4318"}},
			{Kind: "syslog", Config: Config{Address: host + ":6514", TLS: true}},
		} {
			if err := deliverOne(t, cfg); err == nil || !strings.Contains(err.Error(), "is not allowed") {
				t.Fatalf("%s %s: err = %v, want a refused dial", cfg.Kind, host, err)
			}
		}
	}

	resolveTo(t, netip.MustParseAddr("169.254.169.254"))
	cfg := SinkConfig{Kind: "webhook", Config: Config{URL: "https://metadata.werbot.test/"}, Secret: Secret{Current: NewWebhookSecret()}}
	if err := deliverOne(t, cfg); err == nil || !strings.Contains(err.Error(), "169.254.169.254 is not allowed") {
		t.Fatalf("name resolving to a link-local address: err = %v", err)
	}

	for _, addr := range []string{"127.0.0.1:1", "[::1]:1", "10.1.2.3:443", "192.168.0.1:6514", "172.16.0.1:4318", "8.8.8.8:443"} {
		if err := refuseSpecial("tcp", addr, nil); err != nil {
			t.Fatalf("refuseSpecial(%s) = %v, want nil", addr, err)
		}
	}
}

func deliverOne(t *testing.T, cfg SinkConfig) error {
	t.Helper()
	s, err := Open(cfg)
	if err != nil {
		t.Fatalf("Open(%s): %v", cfg.Kind, err)
	}
	return s.Deliver(t.Context(), recs(1))
}

func TestOpenPlaintextLoopbackOnly(t *testing.T) {
	secret := Secret{Current: NewWebhookSecret()}
	for _, cfg := range []SinkConfig{
		{Kind: "webhook", Config: Config{URL: "http://10.0.0.5/hook"}, Secret: secret},
		{Kind: "webhook", Config: Config{URL: "http://sink.example.com/"}, Secret: secret},
		{Kind: "otlp", Config: Config{URL: "http://192.168.1.10:4318"}},
		{Kind: "syslog", Config: Config{Address: "192.168.1.10:514"}},
		{Kind: "syslog", Config: Config{Address: "syslog.example.com"}},
	} {
		if _, err := Open(cfg); err == nil || err.Error() != "plain-text sinks are allowed only on a loopback host" {
			t.Fatalf("Open(%+v) = %v, want the plain-text error", cfg.Config, err)
		}
	}
	for _, cfg := range []SinkConfig{
		{Kind: "webhook", Config: Config{URL: "http://127.0.0.1:8080/"}, Secret: secret},
		{Kind: "webhook", Config: Config{URL: "http://[::1]:8080/"}, Secret: secret},
		{Kind: "webhook", Config: Config{URL: "https://10.0.0.5/hook"}, Secret: secret},
		{Kind: "otlp", Config: Config{URL: "http://localhost:4318"}},
		{Kind: "syslog", Config: Config{Address: "localhost:514"}},
		{Kind: "syslog", Config: Config{Address: "127.0.0.2"}},
		{Kind: "syslog", Config: Config{Address: "192.168.1.10", TLS: true}},
	} {
		if _, err := Open(cfg); err != nil {
			t.Fatalf("Open(%+v) = %v, want nil", cfg.Config, err)
		}
	}
}

func TestSinkIgnoresProxyEnv(t *testing.T) {
	ca := newCA(t)
	leaf, _ := ca.issue(t, x509.ExtKeyUsageServerAuth)
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	srv.StartTLS()
	defer srv.Close()

	proxy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxy.Close()
	var proxied atomic.Int32
	go func() {
		for {
			c, err := proxy.Accept()
			if err != nil {
				return
			}
			proxied.Add(1)
			_ = c.Close()
		}
	}()
	t.Setenv("HTTPS_PROXY", "http://"+proxy.Addr().String())
	t.Setenv("HTTP_PROXY", "http://"+proxy.Addr().String())
	t.Setenv("NO_PROXY", "")
	resolveTo(t, netip.MustParseAddr("127.0.0.1"))

	cfg := SinkConfig{Kind: "webhook", Config: Config{URL: strings.Replace(srv.URL, "127.0.0.1", "sink.werbot.test", 1), CAPEM: ca.pem},
		Secret: Secret{Current: NewWebhookSecret()}}
	if err := deliverOne(t, cfg); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if hits.Load() != 1 || proxied.Load() != 0 {
		t.Fatalf("sink hits = %d, proxy connections = %d; want 1 and 0", hits.Load(), proxied.Load())
	}
}

func TestOpenValidation(t *testing.T) {
	ca := newCA(t)
	_, leafPEM := ca.issue(t, x509.ExtKeyUsageClientAuth)
	certOnly, _, _ := strings.Cut(leafPEM, "-----BEGIN EC PRIVATE KEY")
	badSecret := "whsec_" + strings.Repeat("A", 8)
	for _, tc := range []struct {
		name, want string
		cfg        SinkConfig
	}{
		{"unknown kind", `unknown sink kind "kafka"`, SinkConfig{Kind: "kafka"}},
		{"webhook without url", "sink url must be https://host or http:// to a loopback host", SinkConfig{Kind: "webhook", Secret: Secret{Current: NewWebhookSecret()}}},
		{"webhook ftp url", "sink url must be https://host or http:// to a loopback host", SinkConfig{Kind: "webhook", Config: Config{URL: "ftp://127.0.0.1/"}, Secret: Secret{Current: NewWebhookSecret()}}},
		{"webhook bad secret", "sink secret cannot be opened", SinkConfig{Kind: "webhook", Config: Config{URL: "https://h/"}, Secret: Secret{Current: badSecret}}},
		{"webhook bad previous", "sink secret cannot be opened", SinkConfig{Kind: "webhook", Config: Config{URL: "https://h/"}, Secret: Secret{Current: NewWebhookSecret(), Previous: badSecret}}},
		{"webhook bad ca", "ca_pem holds no certificate", SinkConfig{Kind: "webhook", Config: Config{URL: "https://h/", CAPEM: "junk"}, Secret: Secret{Current: NewWebhookSecret()}}},
		{"syslog without address", "syslog address is required", SinkConfig{Kind: "syslog", Config: Config{TLS: true}}},
		{"syslog bad ca", "ca_pem holds no certificate", SinkConfig{Kind: "syslog", Config: Config{Address: "h", TLS: true, CAPEM: "junk"}}},
		{"syslog cert without key", "client certificate is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "h", TLS: true}, Secret: Secret{ClientCertPEM: certOnly}}},
		{"syslog small max_octets", "max_octets must be 0 or at least 480", SinkConfig{Kind: "syslog", Config: Config{Address: "h", TLS: true, MaxOctets: 100}}},
		{"otlp header newline", "headers are invalid", SinkConfig{Kind: "otlp", Config: Config{URL: "https://h"}, Secret: Secret{Headers: map[string]string{"Authorization": "Bearer t0k\r\nX: y"}}}},
		{"otlp header name", "headers are invalid", SinkConfig{Kind: "otlp", Config: Config{URL: "https://h"}, Secret: Secret{Headers: map[string]string{"bad name": "t0k"}}}},
		{"otlp header control", "headers are invalid", SinkConfig{Kind: "otlp", Config: Config{URL: "https://h"}, Secret: Secret{Headers: map[string]string{"X-Token": "t0k\x01"}}}},
		{"otlp header delete", "headers are invalid", SinkConfig{Kind: "otlp", Config: Config{URL: "https://h"}, Secret: Secret{Headers: map[string]string{"X-Token": "t0k\x7f"}}}},
		{"syslog empty port", "syslog address port is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "127.0.0.1:"}}},
		{"syslog named port", "syslog address port is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "h:syslog", TLS: true}}},
		{"syslog port 0", "syslog address port is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "h:0", TLS: true}}},
		{"syslog port too big", "syslog address port is invalid", SinkConfig{Kind: "syslog", Config: Config{Address: "h:65536", TLS: true}}},
	} {
		_, err := Open(tc.cfg)
		if err == nil || err.Error() != tc.want {
			t.Fatalf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
		if strings.Contains(err.Error(), "t0k") || strings.Contains(err.Error(), "BEGIN") || strings.Contains(err.Error(), badSecret) {
			t.Fatal("Open error holds secret input")
		}
	}
	if _, err := Open(SinkConfig{Kind: "syslog", Config: Config{Address: "h", TLS: true, CAPEM: ca.pem}, Secret: Secret{ClientCertPEM: leafPEM}}); err != nil {
		t.Fatalf("valid syslog: %v", err)
	}
}
