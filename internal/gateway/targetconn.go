package gateway

import (
	"context"
	"net"
)

// dialFunc is Session.Dial.
type dialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// dialWithin is dial whose connections live as long as ctx, the context of the session. A
// connection keeps the methods of its socket.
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
		stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
		switch c := conn.(type) {
		case *net.TCPConn:
			return tcpTarget{c, stop}, nil
		case *net.UDPConn:
			return udpTarget{c, stop}, nil
		}
		return conn, nil
	}
}

// tcpTarget and udpTarget forget the session once their connector closed them.
type tcpTarget struct {
	*net.TCPConn
	forget func() bool
}

func (c tcpTarget) Close() error {
	c.forget()
	return c.TCPConn.Close()
}

type udpTarget struct {
	*net.UDPConn
	forget func() bool
}

func (c udpTarget) Close() error {
	c.forget()
	return c.UDPConn.Close()
}
