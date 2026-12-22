package audit

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// syslogDialTimeout bounds the dial and the TLS handshake of SendSyslog.
const syslogDialTimeout = 15 * time.Second

// errPlaintext twins the text of errPlaintext in
// internal/audit/export (sdk may not import internal); keep both equal.
var (
	errPlaintext  = errors.New("plain-text sinks are allowed only on a loopback host")
	errClientCert = errors.New("client certificate is invalid")
)

// SyslogConfig is a syslog receiver. SendSyslog writes RFC 5424 messages
// framed per RFC 5425 (octet counting) over a new TLS connection per call;
// plain TCP only to a loopback host.
type SyslogConfig struct {
	Address       string // host[:port], port 6514 by default
	CAPEM         string // pins the server CA; empty → system roots
	TLS           bool   // false only on a loopback host
	MaxOctets     int    // frame cap; 0 → 8192, else at least 480
	ClientCertPEM string // client certificate and key as one PEM; empty → none
}

// Validate checks c as SendSyslog uses it; the errors never hold the input.
func (c SyslogConfig) Validate() error {
	_, err := c.open()
	return err
}

// syslogConn is a checked SyslogConfig.
type syslogConn struct {
	addr      string
	tls       *tls.Config // nil → plain TCP
	maxOctets int
}

func (c SyslogConfig) open() (syslogConn, error) {
	host, port, err := syslogAddr(c.Address)
	switch {
	case err != nil:
		return syslogConn{}, err
	case c.MaxOctets != 0 && c.MaxOctets < 480:
		return syslogConn{}, errors.New("max_octets must be 0 or at least 480") // RFC 5424 §6.1 minimum
	case !c.TLS && !isLoopback(host):
		return syslogConn{}, errPlaintext
	}
	s := syslogConn{addr: net.JoinHostPort(host, port), maxOctets: cmp.Or(c.MaxOctets, 8192)}
	if c.TLS {
		if s.tls, err = syslogTLS(c.CAPEM, c.ClientCertPEM, host); err != nil {
			return syslogConn{}, err
		}
	}
	return s, nil
}

// syslogAddr splits "host[:port]" (port 6514 by default) and checks both.
// It refuses a URL: a dial error would repeat its path and query.
func syslogAddr(address string) (host, port string, err error) {
	if strings.ContainsAny(address, "/?#@") {
		return "", "", errors.New("syslog address must be host[:port]")
	}
	host, port, err = net.SplitHostPort(address)
	if err != nil {
		host, port = strings.Trim(address, "[]"), "6514"
	}
	if p, err := strconv.Atoi(port); err != nil || p < 1 || p > 65535 {
		return "", "", errors.New("syslog address port is invalid")
	}
	if host == "" {
		return "", "", errors.New("syslog address is required")
	}
	return host, port, nil
}

// syslogTLS pins caPEM (system roots when empty), checks the server name
// against host and presents the client certificate when one is set.
func syslogTLS(caPEM, clientPEM, host string) (*tls.Config, error) {
	tc, err := tlsConfig(caPEM)
	if err != nil {
		return nil, err
	}
	tc.ServerName = host
	if clientPEM != "" {
		cert, err := tls.X509KeyPair([]byte(clientPEM), []byte(clientPEM))
		if err != nil {
			return nil, errClientCert
		}
		tc.Certificates = []tls.Certificate{cert}
	}
	return tc, nil
}

// SendSyslog writes recs to c in order: MSGID is Class, PRI follows
// Severity, MSG is Body. Syslog has no application ack, so delivered (nil)
// means every frame was written, the write side closed (TLS close_notify)
// and the receiver closed its side without error. ctx ends a write or read
// that a stalled receiver holds.
func SendSyslog(ctx context.Context, c SyslogConfig, recs []Record) error {
	s, err := c.open()
	if err != nil {
		return err
	}
	conn, err := s.dial(ctx)
	if err != nil {
		return fmt.Errorf("syslog: %w", err)
	}
	// ctx (the caller's bound or cancel) ends a write or read that a
	// stalled receiver holds: closing the conn unblocks both.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	hostname, _ := os.Hostname()
	hostname = printable(hostname, 255)
	w := bufio.NewWriter(conn)
	for _, r := range recs {
		_, _ = w.Write(frame(r, hostname, s.maxOctets)) // a write error sticks and Flush returns it
	}
	err = w.Flush()
	if err == nil {
		err = finish(conn)
	} else {
		_ = conn.Close()
	}
	if err != nil {
		return fmt.Errorf("syslog: %w", cmp.Or(ctx.Err(), err))
	}
	return nil
}

// finish closes the write side and reads until the receiver closes its
// side: a receiver that refused the session after the handshake (TLS 1.3
// checks the client certificate then) answers with an alert, an error here.
func finish(conn net.Conn) error {
	defer conn.Close()
	if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil { // *tls.Conn and *net.TCPConn
		return err
	}
	_, err := io.Copy(io.Discard, conn)
	return err
}

func (s syslogConn) dial(ctx context.Context) (net.Conn, error) {
	if s.tls == nil {
		return newDialer(syslogDialTimeout).DialContext(ctx, "tcp", s.addr)
	}
	return (&tls.Dialer{NetDialer: newDialer(syslogDialTimeout), Config: s.tls}).DialContext(ctx, "tcp", s.addr)
}

// frame is "<len> <PRI>1 <TIMESTAMP> <HOSTNAME> werbot - <MSGID> - <MSG>":
// facility 13 (log audit), MSG without a BOM, cut on a rune boundary so the
// whole frame fits in maxOctets.
func frame(r Record, hostname string, maxOctets int) []byte {
	head := fmt.Sprintf("<%d>1 %s %s werbot - %s - ", 13*8+syslogSeverity(r.Severity),
		r.Time.UTC().Format("2006-01-02T15:04:05.000000Z07:00"), hostname, printable(r.Class, 32))
	msg := cut(string(r.Body), max(maxOctets-len(head)-len(strconv.Itoa(maxOctets))-1, 0))
	out := strconv.AppendInt(nil, int64(len(head)+len(msg)), 10)
	out = append(out, ' ')
	out = append(out, head...)
	return append(out, msg...)
}

// syslogSeverity maps OCSF 1–2 to informational, 3–4 to warning, 5–6 to
// critical.
func syslogSeverity(sev int) int {
	switch {
	case sev >= 5:
		return 2
	case sev >= 3:
		return 4
	}
	return 6
}

// printable keeps the printable ASCII of s (RFC 5424 PRINTUSASCII), at most
// n bytes; nothing left is the nil value "-".
func printable(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 33 || r > 126 {
			return -1
		}
		return r
	}, s)
	if s = s[:min(len(s), n)]; s == "" {
		return "-"
	}
	return s
}

// cut is s cut to at most n bytes on a rune boundary.
// It twins cut in internal/audit/export: sdk may not import internal and
// deliberately does not export it (sdk v1 is frozen).
func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
