package httpsfront

import (
	"context"
	"crypto/tls"
	"net"
)

type connKey struct{}

// WithConn is the ConnContext of the front's server: ctx with the connection its
// requests come on.
func WithConn(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		c = tc.NetConn() // the close of TLS sends a goodbye first, which waits for the client too
	}
	return context.WithValue(ctx, connKey{}, c)
}

// CloseConn closes the connection of the request behind ctx at once, with every
// other request on it.
func CloseConn(ctx context.Context) {
	if c, ok := ctx.Value(connKey{}).(net.Conn); ok {
		_ = c.Close()
	}
}
