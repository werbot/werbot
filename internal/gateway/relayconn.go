package gateway

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync"
	"time"

	"connectrpc.com/connect"
)

// RelayCapability is reported with the connector types: this gateway takes SSH
// connections relayed by the server, so the server relays only to it.
const RelayCapability = "ssh-relay"

// relayHandshakeTimeout closes a relayed connection that has not authenticated
// by then: the server holds a stream for it.
const relayHandshakeTimeout = 10 * time.Second

// transportRelay is the transport of a relayed connection.
const transportRelay = "relay"

// relayAddr is the local address of the relay input.
var relayAddr net.Addr = &net.UnixAddr{Name: transportRelay, Net: transportRelay}

// openRelay opens the stream of o and hands it to the SSH server as a
// connection; it returns once that connection is closed. Without the client's
// address the network rules have nothing to decide on: nothing is opened.
func (f *webFront) openRelay(ctx context.Context, o streamOpen) {
	if !o.ClientIP.IsValid() {
		f.log.Warn("relay: stream without a client address")
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // ends the stream
	st, err := f.ctl.OpenStream(ctx, o.Ticket)
	if err != nil {
		f.log.Warn("relay: stream not opened", "code", connect.CodeOf(err).String())
		return
	}
	conn := newRelayConn(st, o.ClientIP)
	if !f.relay.deliver(conn) {
		_ = st.Close("error")
		return
	}
	<-conn.done
	// a write the client does not read holds the stream: Close waits for it
	defer time.AfterFunc(streamCloseWait, cancel).Stop()
	_ = st.Close("closed")
}

// relayConn is a relayed stream as the connection of an SSH client. Close
// only marks it closed and never waits for a write: openRelay ends the stream.
type relayConn struct {
	st     relayStream
	remote net.Addr
	rest   []byte // read from st, not yet by the caller
	once   sync.Once
	done   chan struct{}
}

func newRelayConn(st relayStream, client netip.Addr) *relayConn {
	return &relayConn{st: st, remote: net.TCPAddrFromAddrPort(netip.AddrPortFrom(client, 0)), done: make(chan struct{})}
}

// Read returns the data of the stream; windows and commands are skipped. The
// end of the stream, a broken one too, is io.EOF. The stream may outlive
// Close: what it still brings is not read.
func (c *relayConn) Read(p []byte) (int, error) {
	for !c.closed() {
		if len(c.rest) > 0 {
			n := copy(p, c.rest)
			c.rest = c.rest[n:]
			return n, nil
		}
		data, _, _, _, err := c.st.Read()
		if err != nil && !c.closed() {
			return 0, io.EOF
		}
		c.rest = data
	}
	return 0, net.ErrClosed
}

func (c *relayConn) Write(p []byte) (int, error) {
	if c.closed() {
		return 0, net.ErrClosed
	}
	if err := c.st.Write(p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *relayConn) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *relayConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return nil
}

func (c *relayConn) RemoteAddr() net.Addr { return c.remote }
func (*relayConn) LocalAddr() net.Addr    { return relayAddr }
func (*relayConn) Transport() string      { return transportRelay }

// The SSH server sets no deadline: its limits are timers that close the connection.
func (*relayConn) SetDeadline(time.Time) error      { return nil }
func (*relayConn) SetReadDeadline(time.Time) error  { return nil }
func (*relayConn) SetWriteDeadline(time.Time) error { return nil }

// relayListener hands relayed connections to the SSH server.
type relayListener struct {
	conns chan net.Conn
	once  sync.Once
	done  chan struct{}
}

func newRelayListener() *relayListener {
	return &relayListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

// deliver waits until the server accepts c; false once the listener is closed.
func (l *relayListener) deliver(c net.Conn) bool {
	select {
	case l.conns <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *relayListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *relayListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (*relayListener) Addr() net.Addr { return relayAddr }
