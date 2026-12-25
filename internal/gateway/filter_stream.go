package gateway

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/werbot/werbot/internal/gateway/recorder"
)

// filterOutput passes the output of a filtered terminal or exec through its
// filter before anyone sees it: the connector writes into the filter's
// streams, which record and then write to the client side (tee); the
// connector's own Recording.Output calls are dropped (outputOff), so the
// recording, its observers and the moderators get only filtered bytes. The
// connector gets copies of the session's terminal or exec; the returned func
// closes the streams (their tails reach the client and the recording; a
// later write to a copy is refused) and restores the session's own terminal,
// exec and recording. serve masks an exec before its filter (maskExec), so
// a filter never gets the session credential; it runs the returned func
// right after maskExec's flush. ctx is the context the session is served under.
func filterOutput(ctx context.Context, s *Session) (restore func()) {
	f := s.filter
	if f == nil || s.Terminal == nil && s.Exec == nil {
		return noRestore
	}
	rec := s.Recording
	var streams []*lockedStream
	stream := func(w io.Writer) io.Writer {
		st := &lockedStream{w: f.Stream(tee{ctx: ctx, w: w, rec: rec})}
		streams = append(streams, st)
		return st
	}
	term, exec := s.Terminal, s.Exec
	if term != nil {
		t := *term
		t.ReadWriter = readWriter{Reader: term.ReadWriter, Writer: stream(term.ReadWriter)}
		s.Terminal = &t
	} else {
		e := *exec
		e.Stdout, e.Stderr = stream(exec.Stdout), stream(exec.Stderr)
		s.Exec = &e
	}
	s.Recording = outputOff{rec}
	return func() {
		for _, st := range streams {
			st.close() // a failure ended the session already
		}
		s.Terminal, s.Exec, s.Recording = term, exec, rec
	}
}

func noRestore() {}

// filterFailed reports whether the output filter of s failed.
func (s *Session) filterFailed() bool { return s.filter != nil && s.filter.failed.Load() }

// readWriter is a terminal whose reads and writes go to different ends.
type readWriter struct {
	io.Reader
	io.Writer
}

// tee records what it writes, then writes it to w: the recording keeps the
// output also while a pause holds the client side, as a connector records it. What
// the recording failed on, which ends ctx before Output returns, is not written, nor
// is anything after it; for any other end of ctx the held tail still is.
type tee struct {
	ctx context.Context
	w   io.Writer
	rec RecordingSink
}

func (t tee) Write(p []byte) (int, error) {
	t.rec.Output(p)
	if cause := context.Cause(t.ctx); errors.Is(cause, endCause(recorder.EndReasonRecordingUnavailable)) {
		return 0, cause
	}
	return t.w.Write(p)
}

// outputOff is a recording without the connector's output: the filter's
// streams record it instead.
type outputOff struct{ RecordingSink }

func (outputOff) Output([]byte) {}

// lockedStream serializes the writes of a filter stream: a terminal's
// stdout and stderr may write at once. After close it writes nothing.
type lockedStream struct {
	mu     sync.Mutex
	w      io.WriteCloser
	closed bool
}

func (l *lockedStream) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, io.ErrClosedPipe
	}
	return l.w.Write(p)
}

func (l *lockedStream) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.closed {
		l.closed = true
		_ = l.w.Close()
	}
}
