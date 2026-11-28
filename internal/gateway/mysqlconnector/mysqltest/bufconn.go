package mysqltest

import (
	"bufio"
	"net"
)

// netBuffer is the size of the write buffer, MySQL's net_buffer_length.
const netBuffer = 16 << 10

// bufConn holds the database's writes like a real server's net buffer: a
// reply leaves in few large writes, not one write per row. Writes go out
// when the database reads again (the handshake), after each command and
// on Close.
type bufConn struct {
	net.Conn
	w *bufio.Writer
}

func newBufConn(nc net.Conn) *bufConn {
	return &bufConn{Conn: nc, w: bufio.NewWriterSize(nc, netBuffer)}
}

func (c *bufConn) Write(p []byte) (int, error) { return c.w.Write(p) }

// Read sends the pending writes first: the peer answers only what it got.
func (c *bufConn) Read(p []byte) (int, error) {
	if err := c.w.Flush(); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func (c *bufConn) flush() error { return c.w.Flush() }

// Close sends the pending writes first: go-mysql closes after a failed login's ERR.
func (c *bufConn) Close() error {
	_ = c.w.Flush()
	return c.Conn.Close()
}
