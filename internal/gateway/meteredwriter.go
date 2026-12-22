package gateway

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// answerGrace is how long a request may go on reading its body and writing after
// its session ended or its client left: enough for the answer of a handler that
// ends by itself.
const answerGrace = time.Second

// meteredWriter counts the response bytes and knows whether a write waits for
// the client; the rest reaches the real writer through Unwrap.
type meteredWriter struct {
	http.ResponseWriter
	m       meter
	writing atomic.Int32 // calls that may wait for the client; an upgraded connection counts until the end
}

func (w *meteredWriter) Write(p []byte) (int, error) {
	w.writing.Add(1)
	defer w.writing.Add(-1)
	n, err := w.ResponseWriter.Write(p)
	w.m.down(n)
	return n, err
}

// WriteHeader waits for the client over HTTP/2 when code is informational.
func (w *meteredWriter) WriteHeader(code int) {
	w.writing.Add(1)
	defer w.writing.Add(-1)
	w.ResponseWriter.WriteHeader(code)
}

// FlushError is the Flush of an http.ResponseController.
func (w *meteredWriter) FlushError() error {
	w.writing.Add(1)
	defer w.writing.Add(-1)
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Hijack is that of an http.ResponseController. What the handler does with the
// connection is not seen here, but no other request is on it.
func (w *meteredWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.writing.Add(1)
	}
	return c, rw, err
}

func (w *meteredWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// meteredBody counts the request bytes and knows whether the body is over: read
// to its end or closed.
type meteredBody struct {
	io.ReadCloser
	m    meter
	over atomic.Bool
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.m.up(n)
	if err != nil {
		b.over.Store(true)
	}
	return n, err
}

func (b *meteredBody) Close() error {
	defer b.over.Store(true)
	return b.ReadCloser.Close()
}

// bound ends the reads of body and the writes that wait for a client which sends
// or reads nothing: they would else hold its request, and with it the end of the
// session's log. They fail answerGrace after ctx, the context of the request, ends.
// Once body is over it has no read deadline: over HTTP/1.1 net/http then waits for
// the client to leave, and would take the failed read for that and cancel every
// later request of the connection. That still happens after a handler that neither
// read nor closed a small body and goes on past the deadline; the proxies do one of
// the two. The deadline does not reach a write that waits for the connection and
// not for its HTTP/2 stream, nor the goodbye of TLS after a
// failed write: when one still waits another answerGrace later, the connection is
// closed. Nothing touches the connection once release returned: it may serve
// another request, for which net/http clears the deadlines.
func (w *meteredWriter) bound(ctx context.Context, body *meteredBody) (release func()) {
	released, idle := make(chan struct{}), make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(idle)
		rc, deadline := http.NewResponseController(w.ResponseWriter), time.Now().Add(answerGrace)
		if !body.over.Load() {
			_ = rc.SetReadDeadline(deadline)
		}
		_ = rc.SetWriteDeadline(deadline)
		for wait := 2 * answerGrace; ; wait = answerGrace {
			select {
			case <-released:
				return
			case <-time.After(wait):
			}
			if w.writing.Load() > 0 {
				httpsfront.CloseConn(ctx)
			}
		}
	})
	return func() {
		close(released)
		if !stop() {
			<-idle
		}
	}
}
