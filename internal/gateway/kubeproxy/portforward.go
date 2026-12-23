package kubeproxy

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"
	"k8s.io/streaming/pkg/httpstream/spdy"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

const (
	errNoPortForward = "werbot: port forwarding is restricted for this session"
	errForward       = "werbot: a port-forward needs an upgrade to SPDY/3.1 or to a WebSocket"
	errClientStall   = "werbot: port-forward closed: the client took no data"
	errClusterStall  = "werbot: port-forward closed: the cluster took no data"
	errTruncated     = "truncated" // of a request that ended before its answer, as the proxy core says it
)

const (
	webSocket = "websocket"
	maxPorts  = 256 // bytes of the ports in a line
)

// errSwitch is an answer to an upgrade that is neither a refusal nor the switch the
// client asked for.
var errSwitch = errors.New("kubernetes: the API server did not switch to the protocol")

// forward is a port-forward under way: the gateway passes the bytes between the
// client and the API server and reads of them only which are pings.
type forward struct {
	h        *Handler
	ctx      context.Context // of the request
	protocol string          // to switch to
	header   http.Header     // of the request to the API server
	line     dbproxy.Entry   // of the end
	in, out  atomic.Int64    // bytes from and to the client
	cluster  io.Closer       // the connection to the API server; nil: it did not switch
	stalled  atomic.Pointer[string]
}

// portForward passes a port-forward through to the API server, with a line at its
// start and one at its end. What goes through it is not recorded.
func (h *Handler) portForward(w http.ResponseWriter, r *http.Request, _ PodStream) {
	protocol := forwardProtocol(r)
	switch {
	case h.session.Restrictions.NoPortForward:
		h.refuse(w, r, http.StatusForbidden, reasonForbidden, errNoPortForward)
		return
	case protocol == "":
		h.refuse(w, r, http.StatusBadRequest, reasonBadRequest, errForward)
		return
	}
	release, ok := h.takeStream(w, r)
	if !ok {
		return
	}
	defer release()
	r = forwardRequestOf(r)
	f := &forward{h: h, ctx: r.Context(), protocol: protocol, header: h.forwardHeader(r, protocol), line: h.line("stream_start", r)}
	f.line.Query = gateway.TruncateUTF8(h.session.Secret.Redact(r.URL.RawQuery), maxPorts) // masked before the cut, which could leave half a value
	h.guard.Log(f.line)
	f.line.Kind = "request"
	defer f.end()
	f.serve(w, r)
}

// forwardProtocol is the protocol a port-forward switches to, "" when the gateway
// passes none of what r asks for. A body would go on as the first frames.
func forwardProtocol(r *http.Request) string {
	upgrade := r.Header["Upgrade"]
	if r.ContentLength != 0 || len(upgrade) != 1 || !httpguts.HeaderValuesContainsToken(r.Header["Connection"], "Upgrade") {
		return ""
	}
	switch {
	case strings.EqualFold(upgrade[0], spdy.HeaderSpdy31):
		return spdy.HeaderSpdy31
	case strings.EqualFold(upgrade[0], webSocket) && r.Method == http.MethodGet && sameOrigin(r):
		return webSocket
	}
	return ""
}

// forwardRequestOf is r with the one path the gateway read and, of its query, the
// ports. kubectl names them inside the stream, where the gateway does not read them.
func forwardRequestOf(r *http.Request) *http.Request {
	r = r.WithContext(r.Context()) // a copy: r is the caller's
	u := url.URL{}
	u.Path, _ = pathOf(r) // ServeHTTP refused a path that has none
	if ports := r.URL.Query()["ports"]; len(ports) > 0 {
		u.RawQuery = url.Values{"ports": ports}.Encode()
	}
	r.URL = &u
	return r
}

// serve passes r on over a connection of its own and waits until either side ended
// it or the context did.
func (f *forward) serve(w http.ResponseWriter, r *http.Request) {
	c := f.h.cluster.forUpgrades()
	c.tr.ResponseHeaderTimeout = upgradeWait
	(&httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(c.host)
			pr.Out.Header, pr.Out.Trailer = f.header, nil
		},
		Transport: c, ModifyResponse: f.answer, ErrorHandler: f.failed,
		ErrorLog: log.New(io.Discard, "", 0), // an error is in the line
	}).ServeHTTP(forwardWriter{w, f}, r)
}

// end closes the connection to the cluster before the place is free, and writes the
// line; ReverseProxy closed that of the client.
func (f *forward) end() {
	if f.cluster != nil {
		_ = f.cluster.Close()
	}
	if why := f.stalled.Load(); why != nil {
		f.line.Error = *why
	}
	f.line.ReqBytes, f.line.RespBytes = f.in.Load(), f.out.Load()
	f.line.DurationUS = max(1, (time.Since(f.h.t0) - f.line.T).Microseconds())
	f.h.guard.Log(f.line)
}

// answer is what the client gets of res: a switch to what it offered, or the refusal
// of the cluster in the words that are meant for it, without the headers and trailers
// around them. Anything else is an error.
func (f *forward) answer(res *http.Response) error {
	if res.StatusCode == http.StatusSwitchingProtocols {
		return f.switchTo(res)
	}
	if res.StatusCode < http.StatusBadRequest {
		return errSwitch
	}
	defer time.AfterFunc(upgradeWait, func() { _ = res.Body.Close() }).Stop()
	body := statusOf(refusedUpgrade(res))
	_ = res.Body.Close()
	f.line.Status = res.StatusCode
	res.Header = http.Header{"Content-Type": {"application/json"}, "Cache-Control": {"no-store"}}
	res.Trailer, res.ContentLength, res.Body = nil, int64(len(body)), io.NopCloser(bytes.NewReader(body))
	return nil
}

func (f *forward) switchTo(res *http.Response) error {
	conn, ok := res.Body.(io.ReadWriteCloser)
	if !ok || !strings.EqualFold(res.Header.Get("Upgrade"), f.protocol) || !offered(f.header, res.Header) {
		return errSwitch
	}
	way := carrier{webSocket: f.protocol == webSocket}
	way.spdy = !way.webSocket || strings.HasPrefix(res.Header.Get(headerWSProtocol), tunnelledProtocol)
	res.Status, res.Header = "", pick(res.Header, forwardAnswer) // "": the standard text
	res.Header.Set("Connection", "Upgrade")
	res.Header.Set("Upgrade", f.protocol)
	res.Body, f.cluster = &forwardConn{ReadWriteCloser: conn, f: f, up: way, down: way, stall: f.stall(conn, errClusterStall)}, conn
	return nil
}

// failed answers a request the cluster did not answer. After the switch there is
// nobody to answer.
func (f *forward) failed(w http.ResponseWriter, r *http.Request, err error) {
	if f.line.Status == http.StatusSwitchingProtocols {
		return
	}
	f.line.Status, f.line.Error = http.StatusServiceUnavailable, errUnavailable+cause(err)
	if r.Context().Err() != nil {
		f.line.Error = errTruncated
	}
	unavailable(w, err)
}

// forwardWriter is the client's side of a port-forward: an answer before the answer
// does not reach it, and its connection ends with the context, which ReverseProxy
// does for that to the API server only.
type forwardWriter struct {
	http.ResponseWriter
	f *forward
}

func (w forwardWriter) WriteHeader(code int) {
	if code >= http.StatusOK {
		w.ResponseWriter.WriteHeader(code)
	}
}

func (w forwardWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, err := hijack(w.ResponseWriter)
	if err != nil {
		return nil, nil, err
	}
	w.f.line.Status = http.StatusSwitchingProtocols
	context.AfterFunc(w.f.ctx, func() { _ = conn.Close() })
	c := clientConn{conn, w.f.stall(conn, errClientStall)}
	return c, bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c)), nil
}

// stallTimer bounds the writes to one side: each may take limit, then the connection
// is closed. Nothing else notices a client that left while the cluster reads nothing,
// for the one read of the client waits behind that write. The pieces ReverseProxy
// writes have 32 KiB, so a slow side makes progress in time.
type stallTimer struct {
	*time.Timer
	limit time.Duration
}

// stall is the timer for the writes to conn; why is the reason it closes conn for.
func (f *forward) stall(conn io.Closer, why string) stallTimer {
	t := stallTimer{limit: stallLimit}
	t.Timer = time.AfterFunc(t.limit, func() {
		f.stalled.CompareAndSwap(nil, &why)
		_ = conn.Close()
	})
	t.Stop()
	return t
}

func (t stallTimer) write(w io.Writer, p []byte) (int, error) {
	t.Reset(t.limit)
	defer t.Stop()
	return w.Write(p)
}

// clientConn is the connection to the client.
type clientConn struct {
	*peerConn
	stall stallTimer
}

func (c clientConn) Write(p []byte) (int, error) { return c.stall.write(c.peerConn, p) }

// forwardConn is the connection to the API server with its bytes counted and its
// activity told: what is read goes to the client, what is written came from it.
type forwardConn struct {
	io.ReadWriteCloser
	f        *forward
	up, down carrier
	stall    stallTimer
}

func (c *forwardConn) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	c.count(&c.f.out, &c.down, p[:n])
	return n, err
}

func (c *forwardConn) Write(p []byte) (int, error) {
	n, err := c.stall.write(c.ReadWriteCloser, p)
	c.count(&c.f.in, &c.up, p[:n])
	return n, err
}

func (c *forwardConn) count(n *atomic.Int64, dir *carrier, p []byte) {
	n.Add(int64(len(p)))
	if dir.carries(p) {
		gateway.Touch(c.f.ctx)
	}
}
