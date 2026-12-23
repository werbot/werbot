package kubeproxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"time"
)

// Bounds of a connection after the switch of protocols. Nothing but this package
// ends one then: net/http has let go of it.
var (
	// stallLimit is how long the last output and the status wait for a client that
	// reads nothing. While the command runs there is no limit but the idle one of the
	// session: kubectl may take an output that is cut for a whole one.
	stallLimit = 5 * time.Minute
	// beatEvery is the time between two empty messages. They find a client that
	// left while its input waits unread, and keep the balancers on the way awake.
	beatEvery = 15 * time.Second
	// endGrace is how long a connection stays after the context of its request ended:
	// enough to tell the client why.
	endGrace = time.Second
)

// peerConn is a connection after the switch of protocols, to a client or to the
// API server. Close ends whatever waits on it.
type peerConn struct {
	net.Conn
	r      io.Reader   // Conn, with what net/http read ahead
	frames *spdyFrames // checks what is read; nil: nothing does
	held   *share      // the data that is read and waits
	once   sync.Once
	closed chan struct{}
}

func newPeerConn(c net.Conn, r io.Reader) *peerConn {
	closed := make(chan struct{})
	return &peerConn{Conn: c, r: r, closed: closed, held: newShare(closed)}
}

// hijack takes the connection of a request from net/http. The writers of the
// gateway offer it only through Unwrap, which an http.ResponseController follows
// and the stream packages do not.
func hijack(w http.ResponseWriter) (*peerConn, error) {
	c, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, err
	}
	return newPeerConn(c, rw.Reader), nil
}

func (c *peerConn) Read(p []byte) (int, error) {
	if c.frames != nil {
		return c.frames.read(c.r, p)
	}
	return c.r.Read(p)
}

// Write closes the connection when it fails: half a frame is behind it.
func (c *peerConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		_ = c.Close()
	}
	return n, err
}

// clusterConn is a connection to the API server. A write that fails leaves it open: the
// cluster may have closed it when the command ended, and what it sent before is still to
// be read. The reads end by themselves behind that.
type clusterConn struct{ *peerConn }

func (c clusterConn) Write(p []byte) (int, error) { return c.Conn.Write(p) }

// Close ends every read and write at once, but for one case: another side that reads
// nothing of a full connection holds the goodbye of TLS for 5 s more.
func (c *peerConn) Close() error {
	c.once.Do(func() {
		close(c.closed)
		_ = c.Conn.Close()
	})
	return nil
}

// closeIn closes the connection after d at the latest.
func (c *peerConn) closeIn(d time.Duration) *time.Timer {
	return time.AfterFunc(d, func() { _ = c.Close() })
}

// endWith closes the connection endGrace after ctx ended, unless stop comes first.
func (c *peerConn) endWith(ctx context.Context) (stop func() bool) {
	grace := endGrace
	return context.AfterFunc(ctx, func() { c.closeIn(grace) })
}

// hijacked is the http.Hijacker the WebSocket package asks for.
type hijacked struct {
	http.ResponseWriter
	conn *peerConn
}

func (h hijacked) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.conn, bufio.NewReadWriter(bufio.NewReader(h.conn), bufio.NewWriter(h.conn)), nil
}

// switched is the connection an *http.Transport hands over as the body of the
// answer that switched protocols, for what asks for a net.Conn and uses no more of
// it than that.
type switched struct{ io.ReadWriteCloser }

func (switched) LocalAddr() net.Addr              { return nil }
func (switched) RemoteAddr() net.Addr             { return nil }
func (switched) SetDeadline(time.Time) error      { return http.ErrNotSupported }
func (switched) SetReadDeadline(time.Time) error  { return http.ErrNotSupported }
func (switched) SetWriteDeadline(time.Time) error { return http.ErrNotSupported }
