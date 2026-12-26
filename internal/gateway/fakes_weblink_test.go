package gateway

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
)

// webLink is a webEnv whose streams reach a server over HTTP/2 with the limits
// of the tunnel. The connection is in memory: it works in a synctest bubble.
type webLink struct {
	*webEnv
	gatewayv1connect.UnimplementedTunnelServiceHandler
	streams chan *serverStream
	conns   chan net.Conn
	stall   pauser // while paused nothing passes the connection
	server  net.Conn
}

// serverStream is the server's end of a stream, which ends when out closes.
type serverStream struct {
	out  chan *gatewayv1.StreamFrame
	asks atomic.Int64 // reports of 0 after the first one
}

func linkWeb(t *testing.T, w *webEnv) *webLink {
	t.Helper()
	l := &webLink{webEnv: w, streams: make(chan *serverStream, 1), conns: make(chan net.Conn, 1)}
	mux := http.NewServeMux()
	mux.Handle(gatewayv1connect.NewTunnelServiceHandler(l))
	var h2c http.Protocols
	h2c.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: mux, Protocols: &h2c, ReadHeaderTimeout: time.Minute}
	go func() { _ = srv.Serve(l) }()
	tr := newTransport(nil, nil, "")
	tr.Protocols = &h2c
	tr.DialContext = l.dial
	c := &tunnelClient{}
	c.conn.Store(&tunnelConn{tr: tr, rpc: gatewayv1connect.NewTunnelServiceClient(&http.Client{Transport: tr}, "http://server")})
	t.Cleanup(func() { tr.CloseIdleConnections(); _ = srv.Close() })
	w.wf.ctl = linkControl{w.ctl, c}
	return l
}

// linkControl is a fakeWebControl whose streams come from a real tunnelClient.
type linkControl struct {
	*fakeWebControl
	c *tunnelClient
}

func (l linkControl) OpenStream(ctx context.Context, ticket uuid.UUID) (relayStream, error) {
	return l.c.OpenStream(ctx, ticket)
}

func (l *webLink) dial(context.Context, string, string) (net.Conn, error) {
	client, server := net.Pipe()
	l.server = newStallConn(server, &l.stall)
	l.conns <- l.server
	return newStallConn(client, &l.stall), nil
}

// Accept, Close and Addr make l the listener of its server.
func (l *webLink) Accept() (net.Conn, error) {
	if c, ok := <-l.conns; ok {
		return c, nil
	}
	return nil, net.ErrClosed
}

func (l *webLink) Close() error { close(l.conns); return nil }
func (*webLink) Addr() net.Addr { return &net.TCPAddr{} }

// lose drops the connection, stop holds everything on it until the returned resume.
func (l *webLink) lose() { _ = l.server.Close() }

func (l *webLink) stop() (resume func()) {
	ch := make(chan struct{})
	l.stall.ch.Store(&ch)
	return func() { l.stall.ch.Store(nil); close(ch) }
}

// stallConn is a net.Pipe end that buffers what it writes, as a kernel does:
// a Write succeeds while the link stands still.
type stallConn struct {
	net.Conn
	out chan []byte
	ctx context.Context // ends with Close
	end context.CancelFunc
}

func newStallConn(c net.Conn, stall *pauser) stallConn {
	ctx, cancel := context.WithCancel(context.Background())
	s := stallConn{c, make(chan []byte, 1024), ctx, cancel}
	go func() {
		for {
			select {
			case b := <-s.out:
				_ = stall.hold(ctx)
				_, _ = c.Write(b)
			case <-ctx.Done():
				return
			}
		}
	}()
	return s
}

func (s stallConn) Write(b []byte) (int, error) {
	select {
	case s.out <- bytes.Clone(b):
		return len(b), nil
	case <-s.ctx.Done():
		return 0, net.ErrClosed
	}
}

func (s stallConn) Close() error { s.end(); return s.Conn.Close() }

func (l *webLink) Stream(_ context.Context, st *connect.BidiStream[gatewayv1.StreamRequest, gatewayv1.StreamResponse]) error {
	if _, err := st.Receive(); err != nil { // the ticket
		return err
	}
	s := &serverStream{out: make(chan *gatewayv1.StreamFrame, 16)}
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		s.countAsks(st)
	}()
	l.streams <- s
	for {
		select {
		case f, ok := <-s.out:
			if !ok {
				return nil
			}
			if err := st.Send(&gatewayv1.StreamResponse{Frame: f}); err != nil {
				return err
			}
		case <-gone:
			return nil
		}
	}
}

// countAsks reads st until it ends.
func (s *serverStream) countAsks(st *connect.BidiStream[gatewayv1.StreamRequest, gatewayv1.StreamResponse]) {
	for first := true; ; {
		m, err := st.Receive()
		if err != nil {
			return
		}
		if f, ok := m.GetFrame().GetFrame().(*gatewayv1.StreamFrame_InputTaken); ok {
			if !first && f.InputTaken == 0 {
				s.asks.Add(1)
			}
			first = false
		}
	}
}

// openLinked opens a stream for a new ticket wt and returns the server's end.
func (l *webLink) openLinked(wt WebTicket) *serverStream {
	l.wf.enqueue(streamOpen{Ticket: l.add(wt)})
	return <-l.streams
}

// types sends each key as one message of the browser.
func (s *serverStream) types(keys ...string) {
	for _, k := range keys {
		s.out <- &gatewayv1.StreamFrame{Frame: &gatewayv1.StreamFrame_Data{Data: []byte(k)}}
	}
}

// close ends the stream with reason, as the server does.
func (s *serverStream) close(reason string) {
	s.out <- &gatewayv1.StreamFrame{Frame: &gatewayv1.StreamFrame_Close{Close: &gatewayv1.StreamClose{Reason: reason}}}
	close(s.out)
}
