package audit

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/werbot/werbot/sdk/sdktest/testca"
)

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

// post sends an empty POST to url with an HTTPClient pinned to caPEM.
func post(t *testing.T, caPEM, url string) error {
	t.Helper()
	c, err := HTTPClient(caPEM, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	return err
}

func TestSinkDialRefusesSpecial(t *testing.T) {
	for _, host := range []string{"169.254.169.254", "[fe80::1]", "0.0.0.0", "224.0.0.1", "[ff02::1]", "[::]"} {
		for kind, send := range map[string]func() error{
			"webhook": func() error { return post(t, "", "https://"+host+":443/") },
			"otlp":    func() error { return post(t, "", "https://"+host+":4318/v1/logs") },
			"syslog": func() error {
				return SendSyslog(t.Context(), SyslogConfig{Address: host + ":6514", TLS: true}, recs(1))
			},
		} {
			if err := send(); err == nil || !strings.Contains(err.Error(), "is not allowed") {
				t.Fatalf("%s %s: err = %v, want a refused dial", kind, host, err)
			}
		}
	}

	resolveTo(t, netip.MustParseAddr("169.254.169.254"))
	if err := post(t, "", "https://metadata.werbot.test/"); err == nil || !strings.Contains(err.Error(), "169.254.169.254 is not allowed") {
		t.Fatalf("name resolving to a link-local address: err = %v", err)
	}

	for _, addr := range []string{"127.0.0.1:1", "[::1]:1", "10.1.2.3:443", "192.168.0.1:6514", "172.16.0.1:4318", "8.8.8.8:443"} {
		if err := refuseSpecial("tcp", addr, nil); err != nil {
			t.Fatalf("refuseSpecial(%s) = %v, want nil", addr, err)
		}
	}
}

func TestSinkIgnoresProxyEnv(t *testing.T) {
	ca := testca.New(t)
	leaf, _ := ca.Issue(t, x509.ExtKeyUsageServerAuth)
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

	if err := post(t, ca.PEM, strings.Replace(srv.URL, "127.0.0.1", "sink.werbot.test", 1)); err != nil {
		t.Fatalf("Deliver: %v", err)
	}
	if hits.Load() != 1 || proxied.Load() != 0 {
		t.Fatalf("sink hits = %d, proxy connections = %d; want 1 and 0", hits.Load(), proxied.Load())
	}
}

// TestHTTPClientPolicy: a redirect is the 3xx answer, a foreign CA fails,
// each request uses a new connection.
func TestHTTPClientPolicy(t *testing.T) {
	ca := testca.New(t)
	leaf, _ := ca.Issue(t, x509.ExtKeyUsageServerAuth)
	var mu sync.Mutex
	hits, conns := 0, map[string]bool{}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits, conns[r.RemoteAddr] = hits+1, true
		mu.Unlock()
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	srv.StartTLS()
	defer srv.Close()
	c, err := HTTPClient(ca.PEM, 15*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		resp, err := c.Post(srv.URL, "text/plain", http.NoBody) //nolint:noctx // test request
		if err != nil || resp.StatusCode != http.StatusFound {
			t.Fatalf("POST: %v, want the 302 answer", err)
		}
		_ = resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if hits != 2 || len(conns) != 2 {
		t.Fatalf("hits %d over %d connections, want 2 over 2", hits, len(conns))
	}
	if err := post(t, testca.New(t).PEM, srv.URL); err == nil {
		t.Fatal("a foreign CA was accepted")
	}
	if _, err := HTTPClient("junk", time.Second); err == nil || err.Error() != "ca_pem holds no certificate" {
		t.Fatalf("HTTPClient(junk) = %v", err)
	}
}

// TestHTTPClientHeaderLimit: a sink that answers with headers without an end costs
// 64 KiB, not the 10 MiB that net/http reads by default.
func TestHTTPClientHeaderLimit(t *testing.T) {
	ca := testca.New(t)
	leaf, _ := ca.Issue(t, x509.ExtKeyUsageServerAuth)
	size := 60 << 10
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Filler", strings.Repeat("a", size))
	}))
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{leaf}}
	srv.StartTLS()
	defer srv.Close()
	if err := post(t, ca.PEM, srv.URL); err != nil {
		t.Fatalf("60 KiB: %v", err)
	}
	size = 65 << 10
	if err := post(t, ca.PEM, srv.URL); err == nil || !strings.Contains(err.Error(), "exceeded 65536 bytes") {
		t.Fatalf("65 KiB: %v, want the limit", err)
	}
}
