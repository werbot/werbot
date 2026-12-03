package export

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

func TestSyslogFrame(t *testing.T) {
	r := Record{ID: uuid.New(), Time: time.Date(2026, 11, 14, 13, 0, 0, 123456789, time.FixedZone("MSK", 3*3600)),
		Name: "authentication", Severity: 1, Body: []byte(`{"a":1}`)}
	msg := `<110>1 2026-11-14T10:00:00.123456Z host werbot - authentication - {"a":1}`
	if got := string(frame(r, "host", 8192)); got != fmt.Sprintf("%d %s", len(msg), msg) {
		t.Fatalf("frame = %q", got)
	}
	for sev, pri := range map[int]string{0: "<110>", 2: "<110>", 3: "<108>", 4: "<108>", 5: "<106>", 6: "<106>"} {
		r.Severity = sev
		if f := frame(r, "host", 8192); !bytes.Contains(f, []byte(" "+pri+"1 ")) {
			t.Fatalf("severity %d: %q, want PRI %s", sev, f, pri)
		}
	}
}

func TestSyslogFrameCut(t *testing.T) {
	r := Record{ID: uuid.New(), Time: time.Now(), Name: strings.Repeat("a", 40), Severity: 1, Body: []byte(`{}`)}
	if f := string(frame(r, "host", 8192)); !strings.Contains(f, " werbot - "+strings.Repeat("a", 32)+" - ") {
		t.Fatalf("MSGID not cut to 32: %q", f)
	}
	if got := printable("my host\x7f\x01é", 255); got != "myhost" {
		t.Fatalf("printable = %q", got)
	}
	if got := printable("\x01 ", 32); got != "-" {
		t.Fatalf("printable of nothing printable = %q", got)
	}

	r.Name, r.Body = "big", []byte(strings.Repeat("é", 5000)) // 10 000 bytes
	for _, limit := range []int{8192, 481} {
		f := frame(r, "host", limit)
		n, rest, _ := bytes.Cut(f, []byte(" "))
		if len(f) > limit || len(f) < limit-1 || strconv.Itoa(len(rest)) != string(n) || !utf8.Valid(f) || bytes.Contains(f, []byte("\xef\xbb\xbf")) {
			t.Fatalf("limit %d: frame of %d bytes, prefix %s, rest %d", limit, len(f), n, len(rest))
		}
	}
}

// syslogGot is what one receiver connection got.
type syslogGot struct {
	frames []string
	certs  int
	err    error
}

// syslogReceiver accepts one connection on ln and reads it to the end.
func syslogReceiver(ln net.Listener) <-chan syslogGot {
	ch := make(chan syslogGot, 1)
	go func() {
		var g syslogGot
		defer func() { ch <- g }()
		c, err := ln.Accept()
		if err != nil {
			g.err = err
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if tc, ok := c.(*tls.Conn); ok {
			if g.err = tc.Handshake(); g.err != nil {
				return
			}
			g.certs = len(tc.ConnectionState().PeerCertificates)
		}
		var data []byte
		if data, g.err = io.ReadAll(c); g.err == nil {
			g.frames, g.err = splitFrames(data)
		}
	}()
	return ch
}

// splitFrames parses octet-counted frames (RFC 5425).
func splitFrames(data []byte) ([]string, error) {
	var out []string
	for len(data) > 0 {
		n, rest, ok := bytes.Cut(data, []byte(" "))
		size, err := strconv.Atoi(string(n))
		if !ok || err != nil || size > len(rest) {
			return nil, errors.New("bad frame")
		}
		out = append(out, string(rest[:size]))
		data = rest[size:]
	}
	return out, nil
}

func listen(t *testing.T, cfg *tls.Config) net.Listener {
	t.Helper()
	var ln net.Listener
	var err error
	if cfg == nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
	} else {
		ln, err = tls.Listen("tcp", "127.0.0.1:0", cfg)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// deliverSyslog opens a syslog sink to ln with c and the client
// certificate, delivers recs(3) and returns what the receiver got.
func deliverSyslog(t *testing.T, ln net.Listener, c Config, clientPEM string) (syslogGot, error) {
	t.Helper()
	c.Address = ln.Addr().String()
	s, err := Open(SinkConfig{Kind: "syslog", Config: c, Secret: Secret{ClientCertPEM: clientPEM}})
	if err != nil {
		t.Fatal(err)
	}
	got := syslogReceiver(ln)
	err = s.Deliver(t.Context(), recs(3))
	return <-got, err
}

// wantFrames checks the receiver got the three frames of recs(3) in order.
func wantFrames(t *testing.T, g syslogGot, err error) {
	t.Helper()
	if err != nil || g.err != nil || len(g.frames) != 3 {
		t.Fatalf("deliver: %v; receiver: %d frames, %v", err, len(g.frames), g.err)
	}
	for i, f := range g.frames {
		if !strings.Contains(f, fmt.Sprintf(" werbot - e%d - {\"n\":%d}", i+1, i+1)) {
			t.Fatalf("frame %d = %q", i, f)
		}
	}
}

func TestSyslogTLS(t *testing.T) {
	ca := newCA(t)
	srvCert, _ := ca.issue(t, x509.ExtKeyUsageServerAuth)
	_, clientPEM := ca.issue(t, x509.ExtKeyUsageClientAuth)
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	mutual := &tls.Config{Certificates: []tls.Certificate{srvCert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}
	tls11 := &tls.Config{Certificates: []tls.Certificate{srvCert}, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11} //nolint:gosec // a receiver too old to accept

	g, err := deliverSyslog(t, listen(t, mutual), Config{TLS: true, CAPEM: ca.pem}, clientPEM)
	wantFrames(t, g, err)
	if g.certs != 1 {
		t.Fatalf("client certificates presented = %d, want 1", g.certs)
	}

	// TLS 1.3: the receiver refuses a missing client certificate only after
	// the client's handshake is done, so the frames are written first.
	if g, err = deliverSyslog(t, listen(t, mutual), Config{TLS: true, CAPEM: ca.pem}, ""); err == nil {
		t.Fatalf("a receiver that refused the connection counted as delivered (receiver: %v)", g.err)
	}

	_, err = deliverSyslog(t, listen(t, mutual), Config{TLS: true, CAPEM: newCA(t).pem}, clientPEM)
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); !ok {
		t.Fatalf("foreign CA: err = %v, want a certificate verification error", err)
	}

	if _, err = deliverSyslog(t, listen(t, tls11), Config{TLS: true, CAPEM: ca.pem}, clientPEM); err == nil {
		t.Fatal("a TLS 1.1 receiver was accepted")
	}

	g, err = deliverSyslog(t, listen(t, nil), Config{}, "")
	wantFrames(t, g, err)
}

// TestSyslogDeliverHonoursContext: a receiver that reads to the end but
// never closes holds Deliver in the close handshake; cancelling or timing
// out ctx must end it at once, not after the 15 s delivery bound.
func TestSyslogDeliverHonoursContext(t *testing.T) {
	ln := listen(t, nil)
	release := make(chan struct{})
	defer close(release)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_, _ = io.Copy(io.Discard, c)
				<-release
			}()
		}
	}()
	s, err := Open(SinkConfig{Kind: "syslog", Config: Config{Address: ln.Addr().String()}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
	}{
		{"cancel", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(200*time.Millisecond, cancel)
			return ctx, cancel
		}},
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(t.Context(), 200*time.Millisecond)
		}},
	} {
		ctx, cancel := tc.ctx()
		start := time.Now()
		err := s.Deliver(ctx, recs(3))
		cancel()
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: err = %v, want the context error", tc.name, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("%s: Deliver returned after %s", tc.name, d)
		}
	}
}
