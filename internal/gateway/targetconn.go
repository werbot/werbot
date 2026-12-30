package gateway

import (
	"context"
	"io"
	"net"
)

// dialFunc is Session.Dial.
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// dialWithin is dial whose connections live as long as ctx, the context of the session. A
// connection keeps the methods of its socket. When the access of the session is taken,
// it sends not one byte more.
func dialWithin(ctx context.Context, dial dialFunc) dialFunc {
	return func(dctx context.Context, network, address string) (net.Conn, error) {
		conn, err := dial(dctx, network, address)
		if err != nil {
			return nil, err
		}
		if ctx.Err() != nil {
			_ = conn.Close()
			return nil, net.ErrClosed
		}
		if c, ok := conn.(*net.TCPConn); ok {
			return tcpTarget{c, ctx, context.AfterFunc(ctx, func() { _ = closeTCP(ctx, c) })}, nil
		}
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		if c, ok := conn.(*net.UDPConn); ok {
			return udpTarget{c, ctx, stop}, nil
		}
		return conn, nil
	}
}

// tcpTarget and udpTarget forget the session once their connector closed them.
type tcpTarget struct {
	*net.TCPConn
	session context.Context
	forget  func() bool
}

// Write sends nothing once the access is taken, as the last words of TLS or of a protocol.
func (c tcpTarget) Write(p []byte) (int, error) {
	if taken(c.session) {
		return 0, net.ErrClosed
	}
	return c.TCPConn.Write(p)
}

// ReadFrom is Write for each chunk of r: that of the socket would go past it.
func (c tcpTarget) ReadFrom(r io.Reader) (int64, error) {
	return CopyBuffer(struct{ io.Writer }{c}, r)
}

func (c tcpTarget) Close() error {
	c.forget()
	return closeTCP(c.session, c.TCPConn)
}

// taken reports whether session has ended because its access is gone.
func taken(session context.Context) bool {
	return session.Err() != nil && accessTaken(context.Cause(session))
}

// closeTCP closes c. The system still sends what c holds, unless the access of the
// session is taken: then it drops that.
func closeTCP(session context.Context, c *net.TCPConn) error {
	if taken(session) {
		_ = c.SetLinger(0)
	}
	return c.Close()
}

type udpTarget struct {
	*net.UDPConn
	session context.Context
	forget  func() bool
}

func (c udpTarget) Write(p []byte) (int, error) {
	if taken(c.session) {
		return 0, net.ErrClosed
	}
	return c.UDPConn.Write(p)
}

func (c udpTarget) Close() error {
	c.forget()
	return c.UDPConn.Close()
}
