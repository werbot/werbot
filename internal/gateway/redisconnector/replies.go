package redisconnector

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"sync/atomic"
	"time"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// errUnsolicited is a reply of the database no command waits for.
var errUnsolicited = errors.New("redis: reply without a command")

// maxLoggedError bounds the database error a querylog line keeps.
const maxLoggedError = 512

// replies reads the database's frames and sends each in its turn: a push
// frame, or any frame once the session passes through, as it comes; any
// other the reply of the queue's next slot.
type replies struct {
	q      *queue
	src    *bufio.Reader
	lim    *replyLimit  // the session's limit and masking; nil: plain copy
	resp3  *atomic.Bool // the session's protocol
	log    func(dbproxy.Entry)
	in     *gateway.Input // the commands sent
	secret gateway.Secret // removed from the database errors logged
	pass   bool
	drop   *bufio.Writer // where swapped replies go
	// ra is what src reads (nil: none) and raw the client stream under
	// q.cw: large bulk values go from one to the other (copier.copyRaw).
	ra  *dbproxy.ReadAhead
	raw io.Writer
}

// run sends frames until the database side ends; the error is the one
// that ended it (io.EOF when the database closed).
func (r *replies) run() error {
	for {
		first, err := r.peek()
		if err != nil {
			return err
		}
		if r.pass || first == '>' {
			if _, err := r.copy(r.q.cw); err != nil {
				return err
			}
			continue
		}
		sl, ok := r.q.next()
		if !ok {
			return errUnsolicited
		}
		if err := r.answer(sl, first); err != nil {
			return err
		}
	}
}

// peek waits for the next frame and returns its first byte: the client
// gets what was written before the wait, and the marks at the head of the
// queue are taken before the frame.
func (r *replies) peek() (byte, error) {
	if r.src.Buffered() == 0 {
		if err := r.q.flush(); err != nil {
			return 0, err
		}
	}
	b, err := r.src.Peek(1)
	if err != nil {
		return 0, err
	}
	first := b[0]
	return first, r.marks()
}

// marks takes the marks at the head of the queue: every reply before them
// is sent, so frames pass through from here.
func (r *replies) marks() error {
	for {
		sl, ok := r.q.next()
		if !ok || !sl.mark {
			return nil
		}
		r.pass = true
		sl.e.DurationUS = time.Since(sl.start).Microseconds()
		r.logSent(sl.end, sl.e)
		if err := r.q.done(nil); err != nil {
			return err
		}
	}
}

// answer copies the reply of sl, whose first byte is first, logs its line
// and hands the slot back.
func (r *replies) answer(sl slot, first byte) error {
	e := sl.e
	if first == '-' {
		e.Error = errorText(r.src, r.secret)
	}
	var head []byte
	var err error
	switch {
	case sl.swap != nil:
		if e.Bytes, err = r.copy(r.drop); err == nil {
			err = r.write(sl.swap)
		}
	case sl.barrier:
		e.Bytes, head, err = r.copyHead()
	default:
		e.Bytes, err = r.copy(r.q.cw)
	}
	if err != nil {
		return err
	}
	r.pass = r.pass || sl.pass
	e.DurationUS = time.Since(sl.start).Microseconds()
	r.logSent(sl.end, e)
	return r.q.done(head)
}

// logSent logs e unless the database did not take its command, which ends at end.
func (r *replies) logSent(end int64, e dbproxy.Entry) {
	if r.in.Took(end) {
		r.log(e)
	}
}

// copy copies the next frame to w through the session's limit.
func (r *replies) copy(w *bufio.Writer) (int64, error) {
	r.q.wmu.Lock()
	defer r.q.wmu.Unlock()
	if r.lim != nil {
		r.lim.resp3 = r.resp3.Load()
	}
	c := copier{dst: w, src: r.src, lim: r.lim}
	if w == r.q.cw && r.ra != nil {
		c.ra, c.raw = r.ra, r.raw
	}
	_, n, err := c.reply()
	return n, err
}

// copyHead copies the next frame to the client and returns its first bytes.
func (r *replies) copyHead() (int64, []byte, error) {
	h := &headWriter{w: r.q.cw}
	r.q.wmu.Lock()
	defer r.q.wmu.Unlock()
	w := bufio.NewWriterSize(h, headSize)
	if r.lim != nil {
		r.lim.resp3 = r.resp3.Load()
	}
	_, n, err := copyReply(w, r.src, r.lim)
	if err == nil {
		err = w.Flush()
	}
	return n, h.head, err
}

func (r *replies) write(p []byte) error {
	r.q.wmu.Lock()
	defer r.q.wmu.Unlock()
	_, err := r.q.cw.Write(p)
	return err
}

// errorText is the first line of the error src starts to send, as far as
// it arrived, bounded and without the secrets.
func errorText(src *bufio.Reader, secrets ...gateway.Secret) string {
	p, _ := src.Peek(min(src.Buffered(), maxLoggedError))
	if i := bytes.IndexByte(p, '\r'); i >= 0 {
		p = p[:i]
	}
	text := string(p[min(1, len(p)):])
	for _, s := range secrets {
		text = s.Redact(text)
	}
	return text
}

// headWriter writes to w and keeps the first headSize bytes.
type headWriter struct {
	w    io.Writer
	head []byte
}

func (h *headWriter) Write(p []byte) (int, error) {
	if k := min(len(p), headSize-len(h.head)); k > 0 {
		h.head = append(h.head, p[:k]...)
	}
	return h.w.Write(p)
}
