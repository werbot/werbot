package httpserver

import (
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// answerPart is the most of an answer that one deadline is for.
const answerPart = 32 << 10

// Limits are the times that a client has for its side of a request.
type Limits struct {
	Body   time.Duration            // for the whole body
	Gap    time.Duration            // instead of Body for a Steady request: from one part of the body to the next
	Answer time.Duration            // to take each answerPart of the answer
	Steady func(*http.Request) bool // whose body may take long while bytes arrive
}

// Pace serves requests by next and ends those whose client stands still, with the read
// and write deadlines of the connection or the HTTP/2 stream. A body that is too late
// fails with os.ErrDeadlineExceeded in the handler; a 400 for it becomes 408. The time
// that the handler itself takes has no limit, and neither has a connection that it takes
// over. A handler that sets a write deadline itself has no other one.
func Pace(next http.Handler, l Limits) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pw := &pacedWriter{ResponseWriter: w, rc: http.NewResponseController(w), limit: l.Answer}
		if r.Body != nil && r.Body != http.NoBody {
			b := &pacedBody{ReadCloser: r.Body, w: pw}
			first := l.Body
			if l.Steady(r) {
				first, b.gap = l.Gap, l.Gap
			}
			_ = pw.rc.SetReadDeadline(time.Now().Add(first))
			r = r.WithContext(r.Context())
			r.Body = b
		}
		defer pw.last()
		next.ServeHTTP(pw, r)
	})
}

// pacedBody is a body with a deadline, which the server takes away at the end of the body.
// Until then it also holds for the rest that HTTP/1.1 reads after a handler has returned.
type pacedBody struct {
	io.ReadCloser
	w   *pacedWriter
	gap time.Duration // for the next part; 0: the first deadline is for all

	mu     sync.Mutex
	closed bool // the handler may have returned, and its writer is gone
}

// Close is what a handler calls before it returns while something else still reads the
// body, as a proxy does.
func (b *pacedBody) Close() error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	return b.ReadCloser.Close()
}

func (b *pacedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		b.w.late.Store(true)
	case err == nil && b.gap > 0 && !b.closed:
		_ = b.w.rc.SetReadDeadline(time.Now().Add(b.gap))
	}
	return n, err
}

// pacedWriter gives the client the limit for each part of the answer. Between the parts
// there is no deadline: over HTTP/2 one that passes ends the stream, also when nothing
// waits to be written.
type pacedWriter struct {
	http.ResponseWriter
	rc    *http.ResponseController
	limit time.Duration
	late  atomic.Bool // the body has not arrived in time
	wrote bool
	own   bool // the handler has set its own deadline
}

func (w *pacedWriter) deadline(t time.Time) {
	if !w.own {
		_ = w.rc.SetWriteDeadline(t)
	}
}

// last is the deadline for what the server still holds when the handler has returned.
func (w *pacedWriter) last() {
	if w.wrote {
		w.deadline(time.Now().Add(w.limit))
	}
}

func (w *pacedWriter) WriteHeader(status int) {
	if status == http.StatusBadRequest && w.late.Load() {
		status = http.StatusRequestTimeout
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *pacedWriter) Write(b []byte) (n int, err error) {
	w.wrote = true
	defer w.deadline(time.Time{})
	for part := range slices.Chunk(b, answerPart) {
		w.deadline(time.Now().Add(w.limit))
		m, err := w.ResponseWriter.Write(part)
		if n += m; err != nil {
			return n, err
		}
	}
	return n, nil
}

// Flush is for gRPC, which asks for an http.Flusher.
func (w *pacedWriter) Flush() {
	w.wrote = true
	w.deadline(time.Now().Add(w.limit))
	_ = w.rc.Flush()
	w.deadline(time.Time{})
}

// SetWriteDeadline is for a handler with a limit of its own.
func (w *pacedWriter) SetWriteDeadline(t time.Time) error {
	w.own = true
	return w.rc.SetWriteDeadline(t)
}

func (w *pacedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
