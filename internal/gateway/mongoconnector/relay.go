package mongoconnector

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"strings"

	"github.com/werbot/werbot/internal/connector/mongodb"
)

// msgHead is the header of an OP_MSG with its flagBits.
const msgHead = 20

var le = binary.LittleEndian

func i32(b []byte) int32 { return int32(le.Uint32(b)) } //nolint:gosec // wire int32

var (
	errMalformedReply  = errors.New("mongodb: malformed reply from the database")
	errUnmaskableReply = errors.New("mongodb: reply from the database cannot be masked")
)

// budget is what an agent's reply may still send (max_result_bytes,
// counted as sent: every byte of every frame).
type budget struct{ limit, left int64 }

// budget is the budget of the next reply; nil for a person.
func (c *session) budget() *budget {
	if c.h.Limits == nil {
		return nil
	}
	return &budget{limit: c.h.Limits.MaxResultBytes, left: c.h.Limits.MaxResultBytes}
}

func (b *budget) message() string {
	return "werbot: result exceeds " + strconv.FormatInt(b.limit, 10) + " bytes"
}

// copied is what frame sent of one reply frame: n bytes, the frame's
// requestID and moreToCome (an exhaust stream goes on), whether the
// budget cut it, and whether the gateway had it whole, sent or not.
type copied struct {
	n                int64
	id               int32
	more, cut, whole bool
}

// frame copies the next reply frame of up, which must answer id (the
// client's request, or the previous frame of an exhaust stream), to the client: as received unless the session filters,
// masks or bounds its replies. A frame that is not an OP_MSG reply to id, or one
// over MaxMessage, ends the session.
func (c *session) frame(up *upstream, id int32, lim *budget) (copied, error) {
	var h [msgHead]byte
	if _, err := io.ReadFull(up.r, h[:]); err != nil {
		return copied{}, err
	}
	n := int64(i32(h[0:]))
	if i32(h[12:]) != mongodb.OpMsg || i32(h[8:]) != id || n <= msgHead || n > mongodb.MaxMessage {
		return copied{}, errMalformedReply
	}
	r := copied{n: n, id: i32(h[4:]), more: le.Uint32(h[16:])&mongodb.MoreToCome != 0}
	if lim == nil && c.h.Mask == nil && c.h.Filter == nil {
		_, _ = c.cw.Write(h[:]) // a bufio.Writer error repeats at the copy or the flush
		var err error
		r.whole, err = c.pass(up, n-msgHead)
		return r, err
	}
	return c.bounded(up, h, r, lim)
}

// pass sends the next n bytes of up to the client as they came: those up.r
// holds through cw, then, cw flushed, the rest straight from the read-ahead
// buffers to the stream (no copy through up.r and cw); up.r reads on after
// them. whole reports whether all n came from up, also when the client did
// not get them.
func (c *session) pass(up *upstream, n int64) (whole bool, err error) {
	k := min(int64(up.r.Buffered()), n)
	_, _ = io.CopyN(c.cw, up.r, k) // buffered: no read
	if up.ra == nil {              // a side connection reads directly
		_, err := io.CopyN(c.cw, up.r, n-k)
		return err == nil, cmp.Or(err, c.cw.Flush())
	}
	if err := c.cw.Flush(); err != nil || k == n {
		return k == n, err
	}
	_, err = up.ra.CopyN(c.s.Stream, n-k)
	return err == nil, err
}

// bounded reads a frame whole, validated (Ruling G10), masks and filters its
// values (masked; a frame it cannot rebuild ends the session) and sends it
// within the budget lim. A frame over what lim leaves is never read whole:
// the client gets Unauthorized "werbot: result exceeds <n> bytes" for it,
// and every later frame of the reply is cut too.
func (c *session) bounded(up *upstream, h [msgHead]byte, r copied, lim *budget) (copied, error) {
	var out []byte
	if lim == nil || r.n <= lim.left {
		m, err := mongodb.ReadMessage(io.MultiReader(bytes.NewReader(h[:]), up.r))
		if err != nil {
			return r, errMalformedReply
		}
		r.whole = true
		if out, err = c.masked(m); err != nil {
			return r, err
		}
	} else if _, err := up.r.Discard(int(r.n) - msgHead); err != nil {
		return r, err
	}
	if lim != nil && (out == nil || int64(len(out)) > lim.left) {
		lim.left = 0
		c.wbuf = mongodb.AppendMsg(c.wbuf[:0], c.nextID(), i32(h[8:]), 0, unauthorized(lim.message())) // answers what the frame answered
		r.n, r.cut = int64(len(c.wbuf)), true
		return r, c.write(c.wbuf)
	}
	if lim != nil {
		lim.left -= int64(len(out))
	}
	r.n = int64(len(out))
	return r, c.write(out)
}

// masked is the reply m as the client gets it: every value through h.Mask,
// then the session's output filter (Rulings C16, T3-b). A reply that
// cannot be rebuilt fails the filter under one, else is errUnmaskableReply.
func (c *session) masked(m mongodb.Message) ([]byte, error) {
	if c.h.Mask == nil && c.h.Filter == nil {
		return m.Raw, nil
	}
	out, err := maskedMsg(m, c.cell)
	switch {
	case err == nil:
		return out, nil
	case c.h.Filter != nil:
		return nil, c.h.Filter.Fail()
	}
	return nil, errUnmaskableReply
}

// cell is the value v of field as the client gets it: through h.Mask, then
// h.Filter (field copied: it shares the reply's memory); the filter never
// gets a secret the mask removes.
func (c *session) cell(field string, v []byte) ([]byte, error) {
	if c.h.Mask != nil {
		v = c.h.Mask(v)
	}
	if c.h.Filter == nil {
		return v, nil
	}
	return c.h.Filter.Cell(strings.Clone(field), v)
}

// maskedMsg is the reply m rebuilt with every value of its documents
// passed through cell (mongodb.FilterDoc), without checksum; an error of
// cell, or a document that cannot be rebuilt (past mongodb.MaxMessage), is
// its error.
func maskedMsg(m mongodb.Message, cell func(field string, v []byte) ([]byte, error)) ([]byte, error) {
	body, err := mongodb.FilterDoc(m.Body, cell)
	if err != nil {
		return nil, err
	}
	out := mongodb.AppendMsg(nil, m.RequestID, m.ResponseTo, m.Flags&^mongodb.ChecksumPresent, body)
	for _, s := range m.Seqs {
		at := len(out)
		out = append(append(append(out, 1, 0, 0, 0, 0), s.ID...), 0)
		for _, d := range s.Docs {
			if d, err = mongodb.FilterDoc(d, cell); err != nil {
				return nil, err
			}
			out = append(out, d...)
		}
		le.PutUint32(out[at+1:], uint32(len(out)-at-1)) //nolint:gosec // ≤ MaxMessage
	}
	le.PutUint32(out, uint32(len(out))) //nolint:gosec // ≤ MaxMessage
	return out, nil
}
