package kubeproxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/moby/spdystream"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

const switchSPDY = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: " + spdy.HeaderSpdy31 + "\r\n" +
	httpstream.HeaderProtocolVersion + ": " + protocolV4 + "\r\n\r\n"

// streamsWait is how long a client may take to open its streams.
var streamsWait = 30 * time.Second

var errStreamsMissing = errors.New("kubernetes: the client did not open its streams")

// spdyPeer is a client over SPDY/3.1, with a stream for each channel.
type spdyPeer struct {
	conn    *peerConn
	sc      httpstream.Connection
	o       StreamOptions
	mu      sync.Mutex
	over    bool // no stream is taken
	missing int
	ready   chan struct{} // closed when missing is 0; streams and replies do not change then
	streams [channels]*spdystream.Stream
	replies []<-chan struct{}
}

func acceptSPDY(conn *peerConn, _ http.ResponseWriter, r *http.Request, o StreamOptions) (peer, error) {
	p := &spdyPeer{conn: conn, o: o, ready: make(chan struct{})}
	for ch := range channels {
		if o.has(ch) {
			p.missing++
		}
	}
	if _, err := io.WriteString(conn, switchSPDY); err != nil {
		return nil, err
	}
	conn.frames = newSPDYFrames(true, p.missing, conn.held)
	sc, err := spdy.NewServerConnection(conn, p.accept)
	if err != nil {
		return nil, err
	}
	p.sc = sc
	if err := p.await(r.Context()); err != nil {
		p.end()
		return nil, err
	}
	// kubectl takes a status that is empty for code 0, and to it a connection that broke
	// is the end of every stream. JSON may start with a space; one alone is an error.
	_, _ = p.streams[chanError].Write([]byte{' '}) // a write that failed closed the connection
	return p, nil
}

// accept takes a stream the client opened. One that is not of the command ends the
// connection; it is no error for the package, which would write that to stderr.
func (p *spdyPeer) accept(s httpstream.Stream, replied <-chan struct{}) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch := slices.Index(streamNames[:], s.Headers().Get("streamType"))
	stream, ok := s.(*spdystream.Stream) // always, as the package is written
	if p.over || !ok || ch < 0 || !p.o.has(ch) || p.streams[ch] != nil {
		_ = p.conn.Close()
		return nil
	}
	p.streams[ch], p.replies = stream, append(p.replies, replied)
	if p.missing--; p.missing == 0 {
		close(p.ready)
	}
	return nil
}

// await waits until every stream is open and the client was told so: a write to a
// stream whose reply failed never returns. To a client that was told the command runs, so
// the end of ctx is no error from then on: it needs a status like any other.
func (p *spdyPeer) await(ctx context.Context) error {
	ctx, cancel := context.WithTimeoutCause(ctx, streamsWait, errStreamsMissing)
	defer cancel()
	p.until(p.ready, ctx.Done())
	if !p.complete() {
		if p.gone() {
			return errClientGone
		}
		return context.Cause(ctx)
	}
	defer p.conn.closeIn(streamsWait).Stop() // a client that takes no reply
	for _, c := range p.replies {
		p.until(c, nil)
	}
	if p.gone() { // a reply that failed is sent for the package too
		return errClientGone
	}
	return nil
}

// until waits for c, the end of the connection or that of ctx.
func (p *spdyPeer) until(c, ctx <-chan struct{}) {
	select {
	case <-c:
	case <-p.conn.closed:
	case <-p.sc.CloseChan():
	case <-ctx:
	}
}

// complete tells whether every stream is open. If not, none is taken any more.
func (p *spdyPeer) complete() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.over = p.missing > 0
	return !p.over
}

func (p *spdyPeer) gone() bool {
	select {
	case <-p.conn.closed:
	case <-p.sc.CloseChan():
	default:
		return false
	}
	return true
}

// end closes the connection and frees whoever waits on a stream: the package
// keeps its goroutines until each frame it queued found a reader.
func (p *spdyPeer) end() {
	_ = p.conn.Close()
	p.mu.Lock()
	defer p.mu.Unlock()
	p.over = true
	for _, s := range p.streams {
		if s != nil {
			_ = s.Reset()
		}
	}
	p.conn.held.drop()
}

func (p *spdyPeer) serve(in *inputs) {
	for ch, s := range p.streams {
		if s != nil {
			go func() {
				in.feed(ch, &heldFrames{s: s, held: p.conn.held}, make([]byte, 32<<10))
				if !p.gone() { // else the streams end because the client left
					in.endOf(ch)
				}
			}()
		}
	}
	select {
	case <-p.sc.CloseChan():
	case <-p.conn.closed:
	}
	p.end()
}

func (p *spdyPeer) out(ch int) io.Writer { return p.streams[ch] }

func (p *spdyPeer) bye(status []byte) {
	for ch, s := range p.streams {
		if s == nil {
			continue
		}
		if ch == chanError {
			_, _ = s.Write(status) // a write that failed closed the connection
		}
		_ = s.Close()
	}
}
