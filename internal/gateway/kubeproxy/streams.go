package kubeproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"time"

	"golang.org/x/net/http/httpguts"
)

// Names of the protocols of exec and attach. Version 5 is version 4 with a signal
// that closes the input of the command; it exists over a WebSocket only.
const (
	protocolV4 = "v4.channel.k8s.io"
	protocolV5 = "v5.channel.k8s.io"
)

// Channels of a WebSocket: the first byte of a message.
const (
	chanStdin = iota
	chanStdout
	chanStderr
	chanError // the status of the command, once, at its end
	chanResize
	channels

	chanClose = 255 // of version 5: the next byte is the channel that ends
)

// streamNames are the channels as the headers of a SPDY stream name them.
var streamNames = [channels]string{"stdin", "stdout", "stderr", "error", "resize"}

// errStreams refuses a request before its connection is taken.
var errStreams = &StatusError{
	Code: http.StatusBadRequest, Reason: reasonBadRequest,
	Message: "werbot: an exec needs an upgrade to a WebSocket with v5.channel.k8s.io or v4.channel.k8s.io, or to SPDY/3.1 with v4.channel.k8s.io",
}

// errClientGone is why the streams of a client that left end.
var errClientGone = errors.New("kubernetes: the client left")

// StreamOptions are the streams of a command a client asks for.
type StreamOptions struct{ Stdin, Stdout, Stderr, TTY bool }

// StreamOptionsOf reads the options from the query of an exec or attach. A
// terminal has one output.
func StreamOptionsOf(q url.Values) StreamOptions {
	o := StreamOptions{Stdin: truthy(q, "stdin"), Stdout: truthy(q, "stdout"), Stderr: truthy(q, "stderr"), TTY: truthy(q, "tty")}
	o.Stderr = o.Stderr && !o.TTY
	return o
}

// has reports whether channel ch is one of o.
func (o StreamOptions) has(ch int) bool {
	return [channels]bool{o.Stdin, o.Stdout, o.Stderr, true, o.TTY}[ch]
}

// TerminalSize is the size of a client's terminal.
type TerminalSize struct{ Width, Height uint16 }

// Streams are the streams of a command; nil is one it does not have. Whoever
// stands between a client and the API server wraps them.
type Streams struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Resize         <-chan TerminalSize // closed when no size comes any more
}

// ClientStreams are the streams of a client that switched protocols. Finish must
// be called, whatever happened to the client.
type ClientStreams struct {
	Streams
	conn *peerConn
	peer peer
	in   *inputs
	left chan struct{} // closed when the client left
}

// peer is a client behind one of the two protocols.
type peer interface {
	// out is the output on channel ch.
	out(ch int) io.Writer
	// serve gives in what the client sends until it left.
	serve(in *inputs)
	// bye ends the output and then sends the status of the command.
	bye(status []byte)
}

// AcceptStreams switches r to the protocol its client asks for and waits for the
// streams of o. The context ends with the one of r and when the client left; the
// connection outlives that of r by endGrace, for Finish. A *StatusError comes
// before the switch: nothing is written yet.
func AcceptStreams(w http.ResponseWriter, r *http.Request, o StreamOptions) (*ClientStreams, context.Context, error) {
	accept := acceptorOf(r)
	if accept == nil {
		return nil, nil, errStreams
	}
	conn, err := hijack(w)
	if err != nil {
		return nil, nil, errStreams
	}
	stop := conn.endWith(r.Context())
	p, err := accept(conn, w, r, o)
	if err != nil {
		stop()
		_ = conn.Close()
		return nil, nil, err
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	c := &ClientStreams{conn: conn, peer: p, in: newInputs(o), left: make(chan struct{})}
	c.Streams = c.streams(ctx, o)
	go func() {
		defer close(c.left)
		p.serve(c.in)
		_ = conn.Close()
	}()
	go func() {
		c.beat(o)
		stop()
		c.in.end(errClientGone)
		cancel(errClientGone)
	}()
	return c, ctx, nil
}

// acceptor switches the connection of a request to its protocol.
type acceptor func(conn *peerConn, w http.ResponseWriter, r *http.Request, o StreamOptions) (peer, error)

// acceptorOf is the acceptor for what r asks for; nil: the gateway speaks none of
// it. A body would be read as the first frames.
func acceptorOf(r *http.Request) acceptor {
	if r.ContentLength != 0 || !httpguts.HeaderValuesContainsToken(r.Header["Connection"], "Upgrade") {
		return nil
	}
	switch upgrade := r.Header["Upgrade"]; {
	case httpguts.HeaderValuesContainsToken(upgrade, "websocket"):
		if protocol := webSocketProtocol(r); protocol != "" {
			return func(conn *peerConn, w http.ResponseWriter, r *http.Request, _ StreamOptions) (peer, error) {
				return acceptWebSocket(conn, w, r, protocol)
			}
		}
	case slices.Equal(upgrade, []string{"SPDY/3.1"}) && httpguts.HeaderValuesContainsToken(r.Header["X-Stream-Protocol-Version"], protocolV4):
		return acceptSPDY
	}
	return nil
}

// streams are the ends of c its owner uses.
func (c *ClientStreams) streams(ctx context.Context, o StreamOptions) Streams {
	var s Streams
	if o.Stdin {
		s.Stdin = c.in.r[chanStdin]
	}
	if o.Stdout {
		s.Stdout = c.peer.out(chanStdout)
	}
	if o.Stderr {
		s.Stderr = c.peer.out(chanStderr)
	}
	if o.TTY {
		s.Resize = resizes(ctx, c.in.r[chanResize])
	}
	return s
}

// beat sends an empty message on the first output, now and every beatEvery, until
// the connection is closed; a failed one closes it. kube-apiserver sends the first
// too, so clients know the message.
func (c *ClientStreams) beat(o StreamOptions) {
	ch := chanStdout
	for !o.has(ch) {
		ch++
	}
	out, t := c.peer.out(ch), time.NewTicker(beatEvery)
	defer t.Stop()
	for {
		_, _ = out.Write(nil)
		select {
		case <-t.C:
		case <-c.conn.closed:
			return
		}
	}
}

// EndWith closes the connection endGrace after ctx ended, unless stop comes first:
// ctx is of a session that can be cut while the request goes on. Whoever waits for a
// client that reads nothing is freed then.
func (c *ClientStreams) EndWith(ctx context.Context) (stop func() bool) { return c.conn.endWith(ctx) }

// Finish tells the client how its command ended (nil: with code 0), waits until it
// left, stallLimit at most, and closes the connection. A client leaves once it has
// read the status; to close before that could cut the last output off, for the
// kernel drops it when something of the client comes later.
func (c *ClientStreams) Finish(err error) {
	defer c.conn.closeIn(stallLimit).Stop()
	c.in.refuse()
	c.peer.bye(statusOf(err))
	<-c.left
}
