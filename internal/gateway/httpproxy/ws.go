package httpproxy

import (
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"

	"golang.org/x/net/http/httpguts"
)

// Answers of the proxy to an upgrade it refuses.
const (
	errWebSocket = "werbot: websocket is not allowed"
	errUpgrade   = "werbot: upgrade is not allowed"
	errOrigin    = "werbot: access denied"
	errFiltered  = "werbot: output filter does not support websocket or grpc"
)

// refusal is why a request is refused before the upstream is called, ""
// when it may pass. An upgrade needs AllowWebSocket and the websocket
// protocol (the proxy tunnels nothing else). An upgrade or an unsafe request
// (not GET, HEAD or OPTIONS) that carries an Origin must come from the app's
// own origin: a page of another site, or of another app of the apps domain,
// must not act for the user with the session cookie. A request without
// Origin (a command line client, a local port) is not judged.
func (p *Proxy) refusal(r *http.Request) string {
	up := isUpgrade(r)
	switch {
	case up && !strings.EqualFold(r.Header.Get("Upgrade"), "websocket"):
		return errUpgrade
	case up && !p.cfg.AllowWebSocket:
		return errWebSocket
	case originChecked(r) && !ownOrigin(r):
		return errOrigin
	}
	return ""
}

// originChecked reports whether the Origin of r is judged: an upgrade or an
// unsafe method.
func originChecked(r *http.Request) bool {
	return isUpgrade(r) || !slices.Contains([]string{"", http.MethodGet, http.MethodHead, http.MethodOptions}, r.Method)
}

// ownOrigin reports whether r has no Origin, or one whose host and port are
// those it was sent to, with its scheme: https on the https front, http on
// a local port.
func ownOrigin(r *http.Request) bool {
	origins := r.Header["Origin"]
	if len(origins) != 1 {
		return len(origins) == 0
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	u, err := url.Parse(origins[0])
	return err == nil && strings.EqualFold(u.Scheme, scheme) && strings.EqualFold(u.Host, r.Host)
}

// isUpgrade reports whether r asks to switch protocols.
func isUpgrade(r *http.Request) bool {
	return httpguts.HeaderValuesContainsToken(r.Header["Connection"], "Upgrade")
}

// refuseFrames answers r (true) when the answer to it would be frames, of a
// WebSocket or gRPC, and the session has an output filter, which cannot read
// them. It comes after the policy, whose denial stands, and before an approval.
func (p *Proxy) refuseFrames(w http.ResponseWriter, r *http.Request, in *inbound) bool {
	if p.cfg.Hooks.Filter == nil || !isUpgrade(r) && !isGRPC(requestType(r)) {
		return false
	}
	in.refuse(w, http.StatusForbidden, ErrorBody{Error: errFiltered})
	return true
}

// rewriteOrigin sets the Origin of a checked request (an upgrade or an
// unsafe method) to the upstream's own origin: the proxy compared the
// client's with the host it was sent to, and an app compares Origin with the
// Host it sees. A safe request keeps its Origin.
func (p *Proxy) rewriteOrigin(pr *httputil.ProxyRequest) {
	if originChecked(pr.In) && pr.Out.Header.Get("Origin") != "" {
		pr.Out.Header.Set("Origin", p.target.Scheme+"://"+p.target.Host)
	}
}

// frameCounter counts the data frames (text, binary, continuation) of a
// WebSocket byte stream of RFC 6455, whatever the sizes of the reads that
// feed it; control frames are not counted. It keeps the state of a header
// between calls and skips payloads without reading them.
type frameCounter struct {
	n    atomic.Int64
	hdr  [14]byte // the frame header being read: 2 to 14 bytes
	have int      // bytes of hdr read
	need int      // length of the header, known after 2 bytes; 0 before
	skip uint64   // payload bytes of the current frame still to pass
}

// feed advances over p, the next bytes of the stream.
func (c *frameCounter) feed(p []byte) {
	for len(p) > 0 {
		if c.skip > 0 {
			k := min(uint64(len(p)), c.skip)
			c.skip -= k
			p = p[k:]
			continue
		}
		want := 2 - c.have
		if c.need > 0 {
			want = c.need - c.have
		}
		k := min(len(p), want)
		copy(c.hdr[c.have:], p[:k])
		c.have += k
		p = p[k:]
		if c.need == 0 && c.have >= 2 {
			c.need = headerLen(c.hdr[1])
		}
		if c.need > 0 && c.have == c.need {
			c.finishHeader()
		}
	}
}

// headerLen is the length of a frame header whose second byte is b.
func headerLen(b byte) int {
	n := 2
	switch b & 0x7f {
	case 126:
		n += 2
	case 127:
		n += 8
	}
	if b&0x80 != 0 {
		n += 4 // masking key
	}
	return n
}

// finishHeader counts the frame whose header is complete and sets the
// payload to skip.
func (c *frameCounter) finishHeader() {
	if c.hdr[0]&0x0f < 8 {
		c.n.Add(1)
	}
	switch l := c.hdr[1] & 0x7f; l {
	case 126:
		c.skip = uint64(binary.BigEndian.Uint16(c.hdr[2:4]))
	case 127:
		c.skip = binary.BigEndian.Uint64(c.hdr[2:10])
	default:
		c.skip = uint64(l)
	}
	c.have, c.need = 0, 0
}

// frameConn is the upgraded connection to the upstream with its frames
// counted: what is written to it came from the client, what is read from it
// from the upstream. touch (may be nil) is called for every read or write
// that completed a data frame: frames are the activity of the session. Once
// ctx (may be nil) is over, nothing more of the upstream reaches the client.
type frameConn struct {
	io.ReadWriteCloser
	ctx     context.Context
	in, out frameCounter
	touch   func()
}

func (c *frameConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	if c.ctx != nil && c.ctx.Err() != nil {
		return 0, context.Cause(c.ctx)
	}
	c.count(&c.out, p[:n])
	return n, err
}

func (c *frameConn) Write(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Write(p)
	c.count(&c.in, p[:n])
	return n, err
}

func (c *frameConn) count(fc *frameCounter, p []byte) {
	before := fc.n.Load()
	fc.feed(p)
	if c.touch != nil && fc.n.Load() != before {
		c.touch()
	}
}
