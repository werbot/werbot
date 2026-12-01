package export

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
	"unicode/utf8"
)

// syslogSink writes RFC 5424 messages framed per RFC 5425 (octet counting)
// over a new TLS connection per batch; plain TCP only to a loopback host.
// Syslog has no application ack, so delivered means every frame was
// written, the write side closed (TLS close_notify) and the receiver
// closed its side without error.
type syslogSink struct {
	addr      string
	tls       *tls.Config // nil → plain TCP
	hostname  string
	maxOctets int
}

func openSyslog(c Config, s Secret) (Sink, error) {
	host, port, err := syslogAddr(c.Address)
	switch {
	case err != nil:
		return nil, err
	case c.MaxOctets != 0 && c.MaxOctets < 480:
		return nil, errors.New("max_octets must be 0 or at least 480") // RFC 5424 §6.1 minimum
	case !c.TLS && !isLoopback(host):
		return nil, errPlaintext
	}
	hostname, _ := os.Hostname()
	sink := &syslogSink{addr: net.JoinHostPort(host, port), hostname: printable(hostname, 255), maxOctets: cmp.Or(c.MaxOctets, 8192)}
	if c.TLS {
		if sink.tls, err = syslogTLS(c.CAPEM, s.ClientCertPEM, host); err != nil {
			return nil, err
		}
	}
	return sink, nil
}

// syslogAddr splits "host[:port]" (port 6514 by default) and checks both.
func syslogAddr(address string) (host, port string, err error) {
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

func (s *syslogSink) Deliver(ctx context.Context, batch []Record) error {
	ctx, cancel := context.WithTimeout(ctx, deliveryTimeout)
	defer cancel()
	conn, err := s.dial(ctx)
	if err != nil {
		return fmt.Errorf("syslog: %w", err)
	}
	// ctx (the 15 s bound or the caller's cancel) ends a write or read that
	// a stalled receiver holds: closing the conn unblocks both.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	w := bufio.NewWriter(conn)
	for _, r := range batch {
		_, _ = w.Write(frame(r, s.hostname, s.maxOctets)) // a write error sticks and Flush returns it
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

func (s *syslogSink) dial(ctx context.Context) (net.Conn, error) {
	if s.tls == nil {
		return newDialer().DialContext(ctx, "tcp", s.addr)
	}
	return (&tls.Dialer{NetDialer: newDialer(), Config: s.tls}).DialContext(ctx, "tcp", s.addr)
}

// frame is "<len> <PRI>1 <TIMESTAMP> <HOSTNAME> werbot - <MSGID> - <MSG>":
// facility 13 (log audit), MSG without a BOM, cut on a rune boundary so the
// whole frame fits in maxOctets.
func frame(r Record, hostname string, maxOctets int) []byte {
	head := fmt.Sprintf("<%d>1 %s %s werbot - %s - ", 13*8+syslogSeverity(r.Severity),
		r.Time.UTC().Format("2006-01-02T15:04:05.000000Z07:00"), hostname, printable(r.Name, 32))
	msg := r.Body
	if room := maxOctets - len(head) - len(strconv.Itoa(maxOctets)) - 1; len(msg) > room {
		room = max(room, 0)
		for room > 0 && !utf8.RuneStart(msg[room]) {
			room--
		}
		msg = msg[:room]
	}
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
