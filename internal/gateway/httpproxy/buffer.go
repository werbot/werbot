package httpproxy

import (
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"sync/atomic"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// errBufferFull refuses an answer that does not fit into the buffer of the
// session, alone or beside the answers it holds.
const errBufferFull = refusedAnswer("werbot: response exceeds the output filter buffer")

// answerBuffer counts the bytes of the answers a session holds to mask or filter
// them, dbproxy.MaxFilterBuffer at most: its requests run in parallel. The copy
// masking or filtering makes of an answer is not counted while it is made.
type answerBuffer struct{ used atomic.Int64 }

// take adds n bytes, or none (false) when they do not fit; a negative n gives
// bytes back. It never waits: a slow answer must not hold up the others.
func (b *answerBuffer) take(n int64) bool {
	for {
		used := b.used.Load()
		if n > dbproxy.MaxFilterBuffer-used {
			return false
		}
		if b.used.CompareAndSwap(used, used+n) {
			return true
		}
	}
}

// hold makes size the bytes of the buffer that the answer has.
func (m *answerMask) hold(size int64) error {
	if !m.buffer.take(size - *m.held) {
		return errBufferFull
	}
	*m.held = size
	return nil
}

// release gives back what the answer to in has of the buffer. The request calls
// it at its end, however it ends.
func (m *answerMask) release(in *inbound) {
	if m != nil {
		m.buffer.take(-in.held)
		in.held = 0
	}
}

// read is the whole body of resp, taken from the buffer as it comes: a slow answer
// has only what arrived. One that declares more than the limit or the whole buffer
// is refused unread. An answer past the limit is a refusedAnswer, one that ends
// before its end ErrBrokeOff.
func (m *answerMask) read(resp *http.Response) ([]byte, error) {
	if resp.ContentLength > m.limit {
		return nil, overLimit(m.limit)
	}
	if resp.ContentLength > dbproxy.MaxFilterBuffer {
		return nil, errBufferFull
	}
	return io.ReadAll(&bufferReader{src: resp.Body, m: m})
}

// noLimit is the limit of a session without one of its own.
const noLimit = math.MaxInt64

// bufferReader reads the answer of m from src while it fits.
type bufferReader struct {
	src io.Reader
	m   *answerMask
}

func (r *bufferReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	size := *r.m.held + int64(n)
	if size > r.m.limit {
		return n, overLimit(r.m.limit)
	}
	if full := r.m.hold(size); full != nil {
		return n, full
	}
	if err != nil && !errors.Is(err, io.EOF) {
		err = fmt.Errorf("%w: %w", ErrBrokeOff, err)
	}
	return n, err
}
