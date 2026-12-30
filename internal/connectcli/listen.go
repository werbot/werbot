package connectcli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// SessionHeader carries the session token of an HTTP local port. The gateway
// strips it, and Authorization: Bearer wls_…, before the upstream.
const SessionHeader = "X-Werbot-Session"

// maxHeader caps what the token check reads of a connection.
const maxHeader = 64 << 10

// headerTimeout is how long the token check waits for the first request
// header; tests shorten it.
var headerTimeout = 10 * time.Second

const refusalText = "werbot: invalid local session token\n"

// forbidden is the answer to a connection that fails the token check.
var forbidden = "HTTP/1.1 403 Forbidden\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: " +
	strconv.Itoa(len(refusalText)) + "\r\nConnection: close\r\n\r\n" + refusalText

var errRefused = errors.New("local connection refused")

// ListenSpec is a local port of werbot connect.
type ListenSpec struct {
	// Network is "tcp" (Addr is 127.0.0.1:<port>) or "unix" (Addr is the
	// socket path in a directory privateDir accepts; the socket is made 0600).
	Network, Addr string
	// Token, when set, makes a tcp port HTTP: the first request of every
	// connection must carry it (SessionHeader or Authorization: Bearer), with
	// Host the port on 127.0.0.1, localhost or [::1] and Origin, if any, the
	// same; any other connection gets 403 and is closed (httpConn).
	Token string
	// Once closes the port after its first accepted connection.
	Once bool
	// OnReject, when set, is told why a connection was refused; it is called
	// from several goroutines and the reason never holds the token.
	OnReject func(reason string)
}

// Listen opens the local port of spec. On Linux a connection from a process
// of another user is closed at Accept (peerUID); a connection of an HTTP port
// is checked on its first read, or by admitted, before any byte goes on.
func Listen(ctx context.Context, spec ListenSpec) (net.Listener, error) {
	unix := spec.Network == "unix"
	if unix {
		if err := privateDir(filepath.Dir(spec.Addr)); err != nil {
			return nil, err
		}
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, spec.Network, spec.Addr)
	if err != nil {
		return nil, err
	}
	if unix {
		if err := os.Chmod(spec.Addr, 0o600); err != nil {
			_ = ln.Close()
			return nil, err
		}
	}
	return &guard{Listener: ln, spec: spec, hosts: localHosts(ln.Addr())}, nil
}

// privateDir makes dir a directory only this user can enter before a socket
// is bound in it: created now with mode 0700, or existing (not a symlink),
// this user's and 0700; any other is an error.
func privateDir(dir string) error {
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return err
	}
	if err := os.Mkdir(dir, 0o700); !errors.Is(err, fs.ErrExist) {
		return err // nil: created now
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0o700 || !ownedByMe(fi) {
		return fmt.Errorf("socket directory %s must be this user's with mode 0700", dir)
	}
	return nil
}

// guard is a listener of Listen.
type guard struct {
	net.Listener
	spec  ListenSpec
	hosts []string    // the Host values an HTTP port accepts
	used  atomic.Bool // a Once port took its connection
}

// Accept returns the next connection that passed the peer check: as it is,
// or wrapped for the token check of an HTTP port.
func (g *guard) Accept() (net.Conn, error) {
	for {
		c, err := g.Listener.Accept()
		if err != nil {
			return nil, err
		}
		switch reason := peerRefusal(c); {
		case reason != "":
			g.reject(reason) // before the client can see the end
			_ = c.Close()
		case g.spec.Token != "":
			return &httpConn{Conn: c, g: g}, nil
		case !g.spec.Once || g.claim():
			return c, nil
		default:
			_ = c.Close()
		}
	}
}

// claim takes the one connection of a Once port and closes the port; false
// when another connection took it first.
func (g *guard) claim() bool {
	if !g.used.CompareAndSwap(false, true) {
		return false
	}
	_ = g.Close()
	return true
}

func (g *guard) reject(reason string) {
	if g.spec.OnReject != nil {
		g.spec.OnReject(reason)
	}
}

// peerRefusal is why c comes from a process of another user, or "".
func peerRefusal(c net.Conn) string {
	if peerUID == nil { // the check exists on Linux only
		return ""
	}
	uid, err := peerUID(c)
	switch {
	case err != nil:
		return "peer uid unknown"
	case uid != os.Getuid():
		return "peer uid " + strconv.Itoa(uid)
	}
	return ""
}

// localHosts are the Host values of a request to the TCP port at a; none for
// any other address.
func localHosts(a net.Addr) []string {
	ta, ok := a.(*net.TCPAddr)
	if !ok {
		return nil
	}
	p := strconv.Itoa(ta.Port)
	return []string{"127.0.0.1:" + p, "localhost:" + p, "[::1]:" + p}
}

// httpConn is a connection of an HTTP port: its first request header is read
// and checked before any byte is passed on, then replayed unchanged.
type httpConn struct {
	net.Conn
	g    *guard
	once sync.Once
	err  error
	r    io.Reader // the bytes the check read, then the connection
}

// admitted runs the check of an HTTP port's connection, so that a refused one
// never reaches the gateway; any other connection is admitted.
func admitted(c net.Conn) bool {
	hc, ok := c.(*httpConn)
	return !ok || hc.check() == nil
}

func (c *httpConn) Read(p []byte) (int, error) {
	if err := c.check(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func (c *httpConn) Write(p []byte) (int, error) {
	if err := c.check(); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

// check reads the first request header (at most maxHeader bytes, within
// headerTimeout) once; a refused connection gets 403 and is closed, one that
// sent nothing is closed without an answer or a report.
func (c *httpConn) check() error {
	c.once.Do(func() {
		var seen bytes.Buffer
		_ = c.SetReadDeadline(time.Now().Add(headerTimeout))
		req, err := http.ReadRequest(bufio.NewReader(io.TeeReader(io.LimitReader(c.Conn, maxHeader), &seen)))
		reason := "not an http/1 request"
		if err == nil {
			reason = c.g.refusal(req)
		}
		if reason == "" && c.g.spec.Once && !c.g.claim() {
			reason = "port already used"
		}
		if reason == "" {
			_ = c.SetReadDeadline(time.Time{})
			c.r = io.MultiReader(&seen, c.Conn)
			return
		}
		c.err = errRefused
		if seen.Len() == 0 { // ended, timed out or closed before a byte
			_ = c.Close()
			return
		}
		c.g.reject(reason) // before the client can see the end
		_, _ = io.WriteString(c.Conn, forbidden)
		_ = c.Close()
	})
	return c.err
}

// refusal is why r may not pass, or "". HTTP/2 prior knowledge is refused as
// not HTTP/1.
func (g *guard) refusal(r *http.Request) string {
	switch {
	case r.ProtoMajor != 1:
		return "not an http/1 request"
	case !slices.Contains(g.hosts, r.Host):
		return "foreign host"
	case !sameOrigin(r):
		return "foreign origin"
	case !g.hasToken(r.Header):
		return "invalid session token"
	}
	return ""
}

// sameOrigin reports whether r has no Origin or one of its own scheme and Host.
func sameOrigin(r *http.Request) bool {
	scheme := "http://"
	if r.TLS != nil {
		scheme = "https://"
	}
	o := r.Header.Values("Origin")
	return len(o) == 0 || len(o) == 1 && o[0] == scheme+r.Host
}

// hasToken compares the token of h, from SessionHeader or else from
// Authorization: Bearer, with the port's in constant time.
func (g *guard) hasToken(h http.Header) bool {
	const bearer = "Bearer "
	t := h.Get(SessionHeader)
	if a := h.Get("Authorization"); t == "" && len(a) > len(bearer) && strings.EqualFold(a[:len(bearer)], bearer) {
		t = a[len(bearer):]
	}
	return subtle.ConstantTimeCompare([]byte(t), []byte(g.spec.Token)) == 1
}
