package esconnector

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Bounds of the HTTP server of one session.
const (
	readHeaderTimeout = 30 * time.Second
	maxHeaderBytes    = 1 << 20
)

// serve runs an HTTP/1 server of h on stream until the client closes it
// or ctx ends, then waits for the request in flight.
func serve(ctx context.Context, stream io.ReadWriteCloser, h http.Handler, errLog *log.Logger) error {
	ln := newStreamListener(stream)
	var http1 http.Protocols
	http1.SetHTTP1(true)
	srv := &http.Server{
		Handler: h, ReadHeaderTimeout: readHeaderTimeout, MaxHeaderBytes: maxHeaderBytes, Protocols: &http1,
		BaseContext: func(net.Listener) context.Context { return ctx },
		ConnState: func(_ net.Conn, st http.ConnState) {
			if st == http.StateClosed || st == http.StateHijacked {
				ln.end()
			}
		},
		ErrorLog: errLog,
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

// streamListener hands the server the session's stream once; Accept then
// waits until the listener closes.
type streamListener struct {
	conn        chan net.Conn
	accepted    atomic.Bool
	closed      chan struct{} // Close was called
	ended       chan struct{} // the accepted connection ended
	close, done sync.Once
}

func newStreamListener(stream io.ReadWriteCloser) *streamListener {
	l := &streamListener{conn: make(chan net.Conn, 1), closed: make(chan struct{}), ended: make(chan struct{})}
	l.conn <- streamConn{stream}
	return l
}

func (l *streamListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conn:
		l.accepted.Store(true)
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// Close ends Accept.
func (l *streamListener) Close() error {
	l.close.Do(func() { close(l.closed) })
	return nil
}

// end marks the connection ended, which closes the listener: the session
// has no other.
func (l *streamListener) end() {
	l.done.Do(func() { close(l.ended) })
	_ = l.Close()
}

// wait waits until an accepted connection ended.
func (l *streamListener) wait() {
	if l.accepted.Load() {
		<-l.ended
	}
}

func (*streamListener) Addr() net.Addr { return stubAddr }

// stubAddr is both ends of the stream for the server.
var stubAddr = &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}

// streamConn is the session's stream as a net.Conn: deadlines reach a
// stream that has them, else they are no-ops.
type streamConn struct{ io.ReadWriteCloser }

func (streamConn) LocalAddr() net.Addr  { return stubAddr }
func (streamConn) RemoteAddr() net.Addr { return stubAddr }

func (c streamConn) SetDeadline(t time.Time) error {
	if d, ok := c.ReadWriteCloser.(interface{ SetDeadline(time.Time) error }); ok {
		return d.SetDeadline(t)
	}
	return nil
}

func (c streamConn) SetReadDeadline(t time.Time) error {
	if d, ok := c.ReadWriteCloser.(interface{ SetReadDeadline(time.Time) error }); ok {
		return d.SetReadDeadline(t)
	}
	return nil
}

func (c streamConn) SetWriteDeadline(t time.Time) error {
	if d, ok := c.ReadWriteCloser.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return d.SetWriteDeadline(t)
	}
	return nil
}
