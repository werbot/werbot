package esconnector

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/textproto"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// Bounds of the head of a database reply.
const (
	maxReplyHeader = 10 << 20 // as http.Transport's default MaxResponseHeaderBytes
	max1xx         = 5        // informational replies before the final one
)

var (
	errReplyHeader = errors.New("elasticsearch: reply header too large")
	errMany1xx     = errors.New("elasticsearch: too many informational replies")
	errSwitched    = errors.New("elasticsearch: the database switched protocols")
)

// upstream is the session's one connection to the database, the
// http.RoundTripper of requests sent one at a time (Ruling T9-b): the
// session's server serves the requests of its one client connection in turn
// (HTTP/1 only), and the read-only check sends its own in turn. A request is
// written and its reply read on the caller's goroutine. The connection is
// dialled when there is none and dropped when a reply leaves it unusable
// (Connection: close, a body not read to its end, a cancel, an error) or the
// database closed it while it was idle. No request is sent twice, except
// one the session resends after a refused login (session.RoundTrip).
type upstream struct {
	dial func(context.Context) (net.Conn, error)
	nc   net.Conn
	head headCap
	br   *bufio.Reader
	bw   *bufio.Writer
}

// RoundTrip sends req on the connection and reads its reply head; the
// reply's body streams from the connection, which a cancel of req's context
// closes until the body is closed.
func (u *upstream) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := u.ready(req.Context()); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	nc := u.nc
	stop := context.AfterFunc(req.Context(), func() { _ = nc.Close() })
	res, err := u.exchange(req)
	if err != nil {
		stop()
		u.close()
		return nil, err
	}
	res.Body = &upBody{rc: res.Body, u: u, stop: stop, keep: !res.Close, eof: res.Body == http.NoBody}
	return res, nil
}

// ready dials the connection unless the one kept is still open and quiet.
func (u *upstream) ready(ctx context.Context) error {
	if u.nc != nil && (u.br.Buffered() > 0 || dbproxy.PeerClosed(u.nc)) {
		u.close()
	}
	if u.nc != nil {
		return nil
	}
	nc, err := u.dial(ctx)
	if err != nil {
		return err
	}
	u.nc, u.head = nc, headCap{r: nc, n: -1}
	u.br, u.bw = bufio.NewReader(&u.head), bufio.NewWriter(nc)
	return nil
}

// exchange writes req and reads the head of its final reply: each
// informational one goes to the request's Got1xxResponse trace (the proxy
// passes it on), a 101 is refused (the gateway never asks for an upgrade).
func (u *upstream) exchange(req *http.Request) (*http.Response, error) {
	if err := req.Write(u.bw); err != nil {
		return nil, err
	}
	if err := u.bw.Flush(); err != nil {
		return nil, err
	}
	u.head.n = maxReplyHeader
	defer func() { u.head.n = -1 }()
	trace := httptrace.ContextClientTrace(req.Context())
	for range max1xx + 1 {
		res, err := http.ReadResponse(u.br, req)
		switch {
		case err != nil:
			return nil, err
		case res.StatusCode == http.StatusSwitchingProtocols:
			return nil, errSwitched
		case res.StatusCode >= http.StatusOK:
			return res, nil
		}
		if trace != nil && trace.Got1xxResponse != nil {
			if err := trace.Got1xxResponse(res.StatusCode, textproto.MIMEHeader(res.Header)); err != nil {
				return nil, err
			}
		}
	}
	return nil, errMany1xx
}

// close drops the connection.
func (u *upstream) close() {
	if u.nc != nil {
		_ = u.nc.Close()
		u.nc = nil
	}
}

// upBody is the body of a reply. Close keeps the connection for the next
// request only when the body was read to its end, the database keeps the
// connection and no cancel closed it: an unread rest is never drained.
type upBody struct {
	rc        io.ReadCloser
	u         *upstream
	stop      func() bool // nil once closed
	keep, eof bool
}

func (b *upBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err == io.EOF {
		b.eof = true
	}
	return n, err
}

func (b *upBody) Close() error {
	if b.stop == nil {
		return nil
	}
	if !b.stop() || !b.eof || !b.keep {
		b.u.close()
	}
	b.stop = nil
	return nil
}

// headCap caps the bytes a reply head may take from the connection; n < 0
// is no cap.
type headCap struct {
	r io.Reader
	n int64
}

func (h *headCap) Read(p []byte) (int, error) {
	if h.n < 0 {
		return h.r.Read(p)
	}
	if h.n == 0 {
		return 0, errReplyHeader
	}
	n, err := h.r.Read(p[:min(int64(len(p)), h.n)])
	h.n -= int64(n)
	return n, err
}
