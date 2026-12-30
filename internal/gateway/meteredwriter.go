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
// ends by itself. After an end that took the access away nothing is written.
const answerGrace = time.Second

// meteredWriter counts the response bytes and knows whether a write waits for
// the client; the rest reaches the real writer through Unwrap.
type meteredWriter struct {
	http.ResponseWriter
	m       meter
	writing atomic.Int32 // calls that may wait for the client; an upgraded connection counts until the end

	upgraded atomic.Bool // the connection is the handler's, which refuses the data itself
	alone    bool        // no other request is on the connection (HTTP/1.1)
}

// refused is the end of the session once it took the access away: the client gets
// nothing more then, also not what the gateway holds.
func (w *meteredWriter) refused() error {
	if cause := context.Cause(w.m.ctx); clientCutOff(cause) {
		return cause
	}
	return nil
}

func (w *meteredWriter) Write(p []byte) (int, error) {
	if err := w.refused(); err != nil {
		return 0, err
	}
	w.writing.Add(1)
	defer w.writing.Add(-1)
	n, err := w.ResponseWriter.Write(p)
	w.m.down(n)
	return n, err
}

// WriteHeader waits for the client over HTTP/2 when code is informational.
func (w *meteredWriter) WriteHeader(code int) {
	if w.refused() != nil {
		return
	}
	w.writing.Add(1)
	defer w.writing.Add(-1)
	w.ResponseWriter.WriteHeader(code)
}

// FlushError is the Flush of an http.ResponseController.
func (w *meteredWriter) FlushError() error {
	if err := w.refused(); err != nil {
		return err
	}
	w.writing.Add(1)
	defer w.writing.Add(-1)
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Hijack is that of an http.ResponseController. What the handler does with the
// connection is not seen here, but no other request is on it.
func (w *meteredWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if err := w.refused(); err != nil {
		return nil, nil, err
	}
	c, rw, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.upgraded.Store(true)
		w.writing.Add(1)
	}
	return c, rw, err
}

func (w *meteredWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// cut drops what net/http holds of the answer and fails a write that waits, once
// the access is gone. Over HTTP/2 the stream alone ends, over HTTP/1.1 the
// connection of ctx: the goodbye of TLS behind a write that failed would look like a
// forged record. An upgraded connection is left to its handler, which may still tell
// the client why it ends.
func (w *meteredWriter) cut(ctx context.Context) {
	if w.refused() == nil || w.upgraded.Load() {
		return
	}
	if w.alone {
		httpsfront.CloseConn(ctx)
	}
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(time.Unix(1, 0))
}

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
// the two. The writes fail at once when the end took the access away (cut). The
// deadline does not reach a write that waits for the connection and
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
		w.cut(ctx)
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
		w.cut(ctx) // the session may have ended just now, with the rest of the answer still held
	}
}
