package connectortest

import (
	"bytes"
	"context"
	"net"
	"syscall"
)

// CutConn is a connection to a target that breaks in the write that holds Mark: it takes
// all of it but the last Short bytes, keeps in Took what it took, and is closed. The
// target gets nothing of that write, so it never answers it.
type CutConn struct {
	net.Conn
	Mark  string
	Short int
	Took  []byte
}

// Dial makes c the connection to address: a dialer for one connection.
func (c *CutConn) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, network, address)
	c.Conn = conn
	return c, err
}

func (c *CutConn) Write(p []byte) (int, error) {
	if !bytes.Contains(p, []byte(c.Mark)) {
		return c.Conn.Write(p)
	}
	c.Took = append(c.Took, p[:max(0, len(p)-c.Short)]...)
	_ = c.Close()
	if c.Short > 0 {
		return len(c.Took), syscall.EPIPE
	}
	return len(p), nil
}
