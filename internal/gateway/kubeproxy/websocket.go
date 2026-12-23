package kubeproxy

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/websocket"
)

// Status of a WebSocket the gateway closes. kubectl takes any but the normal one for
// a broken command.
const (
	closeNormal      = 1000 // it did its work
	closeUnsupported = 1003
)

var errFragment = errors.New("kubernetes: a message in fragments")

// webSocketProtocol is the version of the WebSocket r asks for, "" when the
// handshake would fail or a page of another origin opened it.
func webSocketProtocol(r *http.Request) string {
	if r.Method != http.MethodGet || r.Header.Get("Sec-WebSocket-Version") != "13" || r.Header.Get("Sec-WebSocket-Key") == "" || !sameOrigin(r) {
		return ""
	}
	for _, p := range []string{protocolV5, protocolV4} {
		if httpguts.HeaderValuesContainsToken(r.Header.Values("Sec-WebSocket-Protocol"), p) {
			return p
		}
	}
	return ""
}

// sameOrigin reports whether r comes from a page of its own host or from no page.
func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	u, err := url.Parse(origin)
	return origin == "" || err == nil && strings.EqualFold(u.Host, r.Host)
}

// wsPeer is a client over a WebSocket.
type wsPeer struct {
	ws *websocket.Conn
	v5 bool
}

// acceptWebSocket answers the handshake of r with protocol. The package keeps the
// connection until its handler returns, so that waits for the end.
//
// It is golang.org/x/net/websocket and not k8s.io/streaming/pkg/httpstream/wsstream,
// which is built on it: that one keeps a whole message of up to 32 MiB, logs the
// addresses of a broken connection to stderr, tells a client that left as the end
// of its input and closes without waiting for the client to read the last output.
func acceptWebSocket(conn *peerConn, w http.ResponseWriter, r *http.Request, protocol string) (peer, error) {
	ready, over := make(chan *websocket.Conn, 1), make(chan struct{})
	srv := websocket.Server{
		Handshake: func(c *websocket.Config, _ *http.Request) error {
			c.Protocol = []string{protocol}
			return nil
		},
		Handler: func(ws *websocket.Conn) {
			ws.PayloadType = websocket.BinaryFrame
			ready <- ws
			<-conn.closed
		},
	}
	go func() {
		defer close(over)
		srv.ServeHTTP(hijacked{w, conn}, r)
	}()
	select {
	case ws := <-ready:
		return &wsPeer{ws: ws, v5: protocol == protocolV5}, nil
	case <-over:
		return nil, errors.New("kubernetes: the WebSocket handshake failed")
	}
}

// serve passes the messages on piece by piece, so that none is kept, whatever its
// size.
func (p *wsPeer) serve(in *inputs) {
	buf := make([]byte, 32<<10)
	for {
		m, err := p.next()
		if err != nil {
			return
		}
		var ch [1]byte
		if m == nil {
			continue
		}
		if _, err := io.ReadFull(m, ch[:]); err != nil {
			continue // an empty message, or a connection that broke
		}
		if p.v5 && ch[0] == chanClose {
			if _, err := io.ReadFull(m, ch[:]); err == nil {
				in.endOf(int(ch[0]))
			}
			ch[0] = chanClose
		}
		in.feed(int(ch[0]), m, buf)
	}
}

// next is the next message, nil after a ping. One in fragments ends the connection:
// only the first names the channel, and no client of Kubernetes sends any.
func (p *wsPeer) next() (io.Reader, error) {
	f, err := p.ws.NewFrameReader()
	if err != nil {
		return nil, err
	}
	if f.PayloadType() == websocket.ContinuationFrame {
		_ = p.ws.WriteClose(closeUnsupported)
		return nil, errFragment
	}
	if f, err = p.ws.HandleFrame(f); f == nil { // answers a ping
		return nil, err
	}
	return f, err
}

func (p *wsPeer) out(ch int) io.Writer { return &wsWriter{ws: p.ws, buf: []byte{byte(ch)}} } //nolint:gosec // one of channels

func (p *wsPeer) bye(status []byte) {
	_, _ = p.out(chanError).Write(status) // a write that failed closed the connection
	_ = p.ws.WriteClose(closeNormal)
}

// wsWriter sends each write as a message of one channel.
type wsWriter struct {
	ws  *websocket.Conn
	mu  sync.Mutex
	buf []byte // the channel, then the message
}

func (w *wsWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf[:1], p...)
	if _, err := w.ws.Write(w.buf); err != nil {
		return 0, err
	}
	return len(p), nil
}
