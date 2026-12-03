// Package httpstream serves an http.Server over the one stream of a gateway
// session: the stream is the server's only connection.
package httpstream

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Serve runs srv over HTTP/1.1 on stream until the client closes it or ctx
// ends (both nil), then waits for the request in flight. The caller sets
// Handler, the bounds and ErrorLog; Serve sets Protocols, BaseContext (ctx)
// and ConnState.
func Serve(ctx context.Context, stream io.ReadWriteCloser, srv *http.Server) error {
	ln := newListener(stream)
	var http1 http.Protocols
	http1.SetHTTP1(true)
	srv.Protocols = &http1
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	srv.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateClosed || st == http.StateHijacked {
			ln.end()
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close(); _ = stream.Close() })
	defer stop()
	err := srv.Serve(ln)
	_ = srv.Close()
	ln.wait()
	if errors.Is(err, net.ErrClosed) || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// listener hands the server the session's stream once; Accept then waits
// until the listener closes.
type listener struct {
	conn        chan net.Conn
	accepted    atomic.Bool
	closed      chan struct{} // Close was called
	ended       chan struct{} // the accepted connection ended
	close, done sync.Once
}

func newListener(stream io.ReadWriteCloser) *listener {
	l := &listener{conn: make(chan net.Conn, 1), closed: make(chan struct{}), ended: make(chan struct{})}
	l.conn <- conn{stream}
	return l
}

func (l *listener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conn:
		l.accepted.Store(true)
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// Close ends Accept.
func (l *listener) Close() error {
	l.close.Do(func() { close(l.closed) })
	return nil
}

// end marks the connection ended, which closes the listener: the session
// has no other.
func (l *listener) end() {
	l.done.Do(func() { close(l.ended) })
	_ = l.Close()
}

// wait waits until an accepted connection ended.
func (l *listener) wait() {
	if l.accepted.Load() {
		<-l.ended
	}
}

func (*listener) Addr() net.Addr { return loopback }

// loopback is both ends of the stream for the server.
var loopback = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}

// conn is the session's stream as a net.Conn: deadlines reach a stream that
// has them (the server aborts its background read with one), else they are
// no-ops.
type conn struct{ io.ReadWriteCloser }

func (conn) LocalAddr() net.Addr  { return loopback }
func (conn) RemoteAddr() net.Addr { return loopback }

func (c conn) SetDeadline(t time.Time) error {
	if d, ok := c.ReadWriteCloser.(interface{ SetDeadline(time.Time) error }); ok {
		return d.SetDeadline(t)
	}
	return nil
}

func (c conn) SetReadDeadline(t time.Time) error {
	if d, ok := c.ReadWriteCloser.(interface{ SetReadDeadline(time.Time) error }); ok {
		return d.SetReadDeadline(t)
	}
	return nil
}

func (c conn) SetWriteDeadline(t time.Time) error {
	if d, ok := c.ReadWriteCloser.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return d.SetWriteDeadline(t)
	}
	return nil
}
