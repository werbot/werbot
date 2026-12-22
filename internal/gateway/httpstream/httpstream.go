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

	"github.com/werbot/werbot/internal/gateway"
)

// takenGrace is how long a request that took the connection over has after the
// end of ctx to tell the client why; then the connection is closed under it.
const takenGrace = time.Second

// Serve runs srv over HTTP/1.1 on stream until the client closes it or ctx
// ends (both nil), then waits for the request in flight. A request that took
// the connection over (Hijack) stays in flight until that connection is closed,
// takenGrace after the end of ctx at the latest. The caller sets Handler, the
// bounds and ErrorLog; Serve sets Protocols, BaseContext (ctx) and ConnState and
// wraps Handler. A panic of the stream is one of Serve.
func Serve(ctx context.Context, stream io.ReadWriteCloser, srv *http.Server) error {
	ln := newListener(stream)
	var http1 http.Protocols
	http1.SetHTTP1(true)
	srv.Protocols = &http1
	srv.BaseContext = func(net.Listener) context.Context { return ctx }
	srv.ConnState = func(_ net.Conn, st http.ConnState) {
		switch st {
		case http.StateClosed:
			ln.end()
		case http.StateHijacked: // the server reports nothing more of it
			ln.taken.Store(true)
		}
	}
	srv.Handler = ln.holdTaken(srv.Handler)
	stop := context.AfterFunc(ctx, func() { _ = srv.Close(); ln.cut() })
	defer stop()
	err := srv.Serve(ln)
	_ = srv.Close()
	ln.wait()
	if ln.pump != nil {
		_ = ln.pump.Wait() // panics as the pump did
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// listener hands the server the session's stream once; Accept then waits
// until the listener closes.
type listener struct {
	conn        chan net.Conn
	stream      *closeConn
	pump        *gateway.Guard // of a stream without deadlines
	accepted    atomic.Bool
	taken       atomic.Bool   // a request took the connection over
	closed      chan struct{} // Close was called
	ended       chan struct{} // the accepted connection ended
	close, done sync.Once
}

func newListener(stream io.ReadWriteCloser) *listener {
	l := &listener{conn: make(chan net.Conn, 1), closed: make(chan struct{}), ended: make(chan struct{})}
	if _, ok := stream.(interface{ SetReadDeadline(time.Time) error }); !ok {
		stream, l.pump = pump(stream)
	}
	l.stream = &closeConn{conn: conn{stream}, closed: make(chan struct{})}
	l.conn <- l.stream
	return l
}

// cut closes the connection at the end of the session: at once, or takenGrace
// later when a request took it over and does not close it before.
func (l *listener) cut() {
	if l.taken.Load() {
		select {
		case <-l.stream.closed:
		case <-time.After(takenGrace):
		}
	}
	_ = l.stream.Close()
}

// holdTaken keeps a request of h that took the connection over in flight until
// the connection is closed: by its new owner, by the end of the session, or
// here when h did not return normally.
func (l *listener) holdTaken(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		returned := false
		defer func() {
			if !l.taken.Load() {
				return
			}
			if !returned {
				_ = l.stream.Close()
			}
			<-l.stream.closed
			l.end()
		}()
		h.ServeHTTP(w, r)
		returned = true
	})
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

// closeConn is a conn that tells when it was closed.
type closeConn struct {
	conn
	once   sync.Once
	closed chan struct{}
}

func (c *closeConn) Close() (err error) {
	c.once.Do(func() {
		err = c.conn.Close()
		close(c.closed)
	})
	return err
}

// pumped is a stream without deadlines whose pending Read still ends by a
// deadline in the past and by Close: without the first a request cannot take
// the connection over before the client sends its next byte. A deadline to come
// is none, and a Write has none.
type pumped struct {
	io.WriteCloser          // the stream
	in             net.Conn // what the pump read of it
}

// pump reads stream until it ends or the result is closed, on a goroutine of g:
// a Read may wait until the front closes the stream, so nobody waits for it.
func pump(stream io.ReadWriteCloser) (_ pumped, g *gateway.Guard) {
	in, out := net.Pipe()
	g = gateway.NewGuard(func() { _, _ = out.Close(), stream.Close() }, gateway.Secret{})
	g.Detach(func() error {
		_, _ = io.Copy(out, stream)
		return out.Close()
	})
	return pumped{WriteCloser: stream, in: in}, g
}

func (p pumped) Read(b []byte) (int, error) { return p.in.Read(b) }

func (p pumped) Close() error {
	_ = p.in.Close()
	return p.WriteCloser.Close()
}

func (p pumped) SetReadDeadline(t time.Time) error {
	if t.After(time.Now()) {
		t = time.Time{}
	}
	return p.in.SetReadDeadline(t)
}

func (p pumped) SetDeadline(t time.Time) error { return p.SetReadDeadline(t) }
