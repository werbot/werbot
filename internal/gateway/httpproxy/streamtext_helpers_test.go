package httpproxy

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// quietFilter is a filter whose streams write an unfinished line later, from the
// goroutine of a timer, as a filter for terminals does.
type quietFilter struct {
	panFilter
	open, got atomic.Int64  // the streams not closed, the bytes they got
	late      chan struct{} // gets one when a timer is about to write
	dst       atomic.Pointer[io.Writer]
}

func newQuietFilter() *quietFilter { return &quietFilter{late: make(chan struct{}, 100)} }

func (f *quietFilter) Stream(dst io.Writer) io.WriteCloser {
	f.open.Add(1)
	f.dst.Store(&dst)
	return &quietStream{f: f, dst: dst}
}

type quietStream struct {
	f      *quietFilter
	dst    io.Writer
	mu     sync.Mutex
	held   []byte
	timer  *time.Timer
	closed bool
	err    error
}

func (s *quietStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.f.got.Add(int64(len(p)))
	s.held = append(s.held, p...)
	s.flush(bytes.LastIndexByte(s.held, '\n') + 1)
	if s.timer != nil {
		s.timer.Stop()
	}
	s.timer = time.AfterFunc(5*time.Millisecond, s.quiet)
	return len(p), s.err
}

func (s *quietStream) quiet() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed && len(s.held) > 0 {
		s.f.late <- struct{}{}
		s.flush(len(s.held))
	}
}

// flush writes the first n bytes it holds; the lock is held.
func (s *quietStream) flush(n int) {
	if n > 0 && s.err == nil {
		_, s.err = s.dst.Write(s.f.Cell("", s.held[:n]))
	}
	s.held = s.held[n:]
}

func (s *quietStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.f.open.Add(-1)
	s.closed = true
	if s.timer != nil {
		s.timer.Stop()
	}
	s.flush(len(s.held))
	return s.err
}

// heldWriter is a client that takes nothing before free is closed; busy is
// closed when its first bytes wait.
type heldWriter struct {
	*httptest.ResponseRecorder
	once       sync.Once
	busy, free chan struct{}
}

func (w *heldWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.busy) })
	<-w.free
	return w.ResponseRecorder.Write(p)
}

// serve runs r through p and returns a channel closed at the end of the request.
func serve(p *Proxy, w http.ResponseWriter, r *http.Request) <-chan struct{} {
	done := make(chan struct{})
	go func() { defer close(done); p.ServeHTTP(w, r) }()
	return done
}

// ends fails when c is not closed, or gets nothing, in time.
func ends(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		require.Fail(t, what+" did not come")
	}
}
