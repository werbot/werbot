package redisconnector

import (
	"io"
	"sync/atomic"
	"time"
)

// drainTimeout bounds how long a session whose client has ended its input waits
// for the database; a variable for the tests.
var drainTimeout = 5 * time.Second

// pace knows since when the replies wait for the database: since the last byte of
// it or the last write to the client, whichever ended later, and not at all while
// the client takes a write.
type pace struct {
	t0      time.Time     // the start of the session
	wait    time.Duration // drainTimeout
	last    atomic.Int64  // nanoseconds from t0; stored before writing ends
	writing atomic.Bool
}

func (p *pace) now() int64 { return int64(time.Since(p.t0)) }

// pacedReader is what the database sends.
type pacedReader struct {
	io.Reader
	*pace
}

func (r pacedReader) Read(b []byte) (int, error) {
	n, err := r.Reader.Read(b)
	r.last.Store(r.now())
	return n, err
}

// pacedWriter is the client stream.
type pacedWriter struct {
	io.Writer
	*pace
}

func (w pacedWriter) Write(b []byte) (int, error) {
	w.writing.Store(true)
	n, err := w.Writer.Write(b)
	w.last.Store(w.now())
	w.writing.Store(false)
	return n, err
}

// drain calls end once the replies have waited p.wait for the database at a stretch,
// from now on. A client that is still reading has all the time it needs: only a
// write to it that fails tells that it has left.
func (p *pace) drain(end func()) { p.drainFrom(p.now(), end) }

func (p *pace) drainFrom(from int64, end func()) {
	time.AfterFunc(time.Duration(from-p.now())+p.wait, func() {
		if p.writing.Load() {
			p.drain(end)
			return
		}
		if last := p.last.Load(); last > from {
			p.drainFrom(last, end)
			return
		}
		end()
	})
}
