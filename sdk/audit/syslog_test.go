package audit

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

	"github.com/werbot/werbot/sdk/sdktest/testca"
)

func TestSyslogFrame(t *testing.T) {
	r := Record{ID: uuid.New(), Time: time.Date(2026, 11, 14, 13, 0, 0, 123456789, time.FixedZone("MSK", 3*3600)),
		Class: "authentication", Severity: 1, Body: []byte(`{"a":1}`)}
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
	r := Record{ID: uuid.New(), Time: time.Now(), Class: strings.Repeat("a", 40), Severity: 1, Body: []byte(`{}`)}
	if f := string(frame(r, "host", 8192)); !strings.Contains(f, " werbot - "+strings.Repeat("a", 32)+" - ") {
		t.Fatalf("MSGID not cut to 32: %q", f)
	}
	if got := printable("my host\x7f\x01é", 255); got != "myhost" {
		t.Fatalf("printable = %q", got)
	}
	if got := printable("\x01 ", 32); got != "-" {
		t.Fatalf("printable of nothing printable = %q", got)
	}

	r.Class, r.Body = "big", []byte(strings.Repeat("é", 5000)) // 10 000 bytes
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

// deliverSyslog sends recs(3) to ln with c and the client certificate and
// returns what the receiver got.
func deliverSyslog(t *testing.T, ln net.Listener, c SyslogConfig, clientPEM string) (syslogGot, error) {
	t.Helper()
	c.Address, c.ClientCertPEM = ln.Addr().String(), clientPEM
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	got := syslogReceiver(ln)
	err := SendSyslog(t.Context(), c, recs(3))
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
	ca := testca.New(t)
	srvCert, _ := ca.Issue(t, x509.ExtKeyUsageServerAuth)
	_, clientPEM := ca.Issue(t, x509.ExtKeyUsageClientAuth)
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	mutual := &tls.Config{Certificates: []tls.Certificate{srvCert}, ClientCAs: pool, ClientAuth: tls.RequireAndVerifyClientCert}
	tls11 := &tls.Config{Certificates: []tls.Certificate{srvCert}, MinVersion: tls.VersionTLS10, MaxVersion: tls.VersionTLS11} //nolint:gosec // a receiver too old to accept

	g, err := deliverSyslog(t, listen(t, mutual), SyslogConfig{TLS: true, CAPEM: ca.PEM}, clientPEM)
	wantFrames(t, g, err)
	if g.certs != 1 {
		t.Fatalf("client certificates presented = %d, want 1", g.certs)
	}

	// TLS 1.3: the receiver refuses a missing client certificate only after
	// the client's handshake is done, so the frames are written first.
	if g, err = deliverSyslog(t, listen(t, mutual), SyslogConfig{TLS: true, CAPEM: ca.PEM}, ""); err == nil {
		t.Fatalf("a receiver that refused the connection counted as delivered (receiver: %v)", g.err)
	}

	_, err = deliverSyslog(t, listen(t, mutual), SyslogConfig{TLS: true, CAPEM: testca.New(t).PEM}, clientPEM)
	if _, ok := errors.AsType[*tls.CertificateVerificationError](err); !ok {
		t.Fatalf("foreign CA: err = %v, want a certificate verification error", err)
	}

	if _, err = deliverSyslog(t, listen(t, tls11), SyslogConfig{TLS: true, CAPEM: ca.PEM}, clientPEM); err == nil {
		t.Fatal("a TLS 1.1 receiver was accepted")
	}

	g, err = deliverSyslog(t, listen(t, nil), SyslogConfig{}, "")
	wantFrames(t, g, err)
}

// TestSyslogAddressIsHostPort: an address with a path, a query or user info is
// refused before anything is dialed, and the error does not repeat it.
func TestSyslogAddressIsHostPort(t *testing.T) {
	for _, address := range []string{"https://h:6514/leak?token=leak", "https://h", "h/leak", "h?leak", "h#leak", "leak@h", "leak:leak@h:6514", "h/leak:6514", "h:6514/leak"} {
		c := SyslogConfig{Address: address, TLS: true}
		for _, err := range []error{c.Validate(), SendSyslog(t.Context(), c, recs(1))} {
			if err == nil || err.Error() != "syslog address must be host[:port]" {
				t.Errorf("%s: err = %v", address, err)
			}
		}
	}
	for _, address := range []string{"h", "h.example.test:514", "127.0.0.1", "127.0.0.1:514", "::1", "[::1]", "[::1]:514"} {
		if err := (SyslogConfig{Address: address, TLS: true}).Validate(); err != nil {
			t.Errorf("%s: err = %v", address, err)
		}
	}
}

// TestSyslogDeliverHonoursContext: a receiver that reads to the end but
// never closes holds SendSyslog in the close handshake; cancelling or
// timing out ctx must end it at once, not after the 15 s delivery bound.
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
	c := SyslogConfig{Address: ln.Addr().String()}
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
		err := SendSyslog(ctx, c, recs(3))
		cancel()
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s: err = %v, want the context error", tc.name, err)
		}
		if d := time.Since(start); d > 5*time.Second {
			t.Fatalf("%s: Deliver returned after %s", tc.name, d)
		}
	}
}
