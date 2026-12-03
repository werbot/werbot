package mongoconnector

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"io"
	"strconv"

	"go.mongodb.org/mongo-driver/v2/x/bsonx/bsoncore"

	"github.com/werbot/werbot/internal/connector/mongodb"
)

// msgHead is the header of an OP_MSG with its flagBits.
const msgHead = 20

var le = binary.LittleEndian

func i32(b []byte) int32 { return int32(le.Uint32(b)) } //nolint:gosec // wire int32

var errMalformedReply = errors.New("mongodb: malformed reply from the database")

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
// requestID and moreToCome (an exhaust stream goes on), and whether the
// budget cut it.
type copied struct {
	n         int64
	id        int32
	more, cut bool
}

// frame copies the next reply frame of up, which must answer id (the
// client's request, or the previous frame of an exhaust stream), to the client: as received unless the session masks or
// bounds its replies. A frame that is not an OP_MSG reply to id, or one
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
	if lim == nil && c.h.Mask == nil {
		_, _ = c.cw.Write(h[:]) // a bufio.Writer error repeats at the copy or the flush
		return r, c.pass(up, n-msgHead)
	}
	return c.bounded(up, h, r, lim)
}

// pass sends the next n bytes of up to the client as they came: those up.r
// holds through cw, then, cw flushed, the rest straight from the read-ahead
// buffers to the stream (no copy through up.r and cw); up.r reads on after
// them.
func (c *session) pass(up *upstream, n int64) error {
	k := min(int64(up.r.Buffered()), n)
	_, _ = io.CopyN(c.cw, up.r, k) // buffered: no read
	if up.ra == nil {              // a side connection reads directly
		_, err := io.CopyN(c.cw, up.r, n-k)
		return cmp.Or(err, c.cw.Flush())
	}
	if err := c.cw.Flush(); err != nil || k == n {
		return err
	}
	_, err := up.ra.CopyN(c.s.Stream, n-k)
	return err
}

// bounded reads a frame whole, validated (Ruling G10), masks its strings
// (h.Mask, Ruling O5) and sends it within the budget lim. A frame over
// what lim leaves is never read whole: the client gets Unauthorized
// "werbot: result exceeds <n> bytes" for it, and every later frame of the
// reply is cut too.
func (c *session) bounded(up *upstream, h [msgHead]byte, r copied, lim *budget) (copied, error) {
	var out []byte
	if lim == nil || r.n <= lim.left {
		m, err := mongodb.ReadMessage(io.MultiReader(bytes.NewReader(h[:]), up.r))
		if err != nil {
			return r, errMalformedReply
		}
		out = m.Raw
		if c.h.Mask != nil {
			out = maskedMsg(m, c.h.Mask)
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

// maskedMsg is the reply m rebuilt with every string value of its
// documents masked, without checksum.
func maskedMsg(m mongodb.Message, mask func([]byte) []byte) []byte {
	out := mongodb.AppendMsg(nil, m.RequestID, m.ResponseTo, m.Flags&^mongodb.ChecksumPresent, maskDoc(nil, m.Body, mask))
	for _, s := range m.Seqs {
		at := len(out)
		out = append(append(append(out, 1, 0, 0, 0, 0), s.ID...), 0)
		for _, d := range s.Docs {
			out = maskDoc(out, d, mask)
		}
		le.PutUint32(out[at+1:], uint32(len(out)-at-1)) //nolint:gosec // ≤ MaxMessage
	}
	le.PutUint32(out, uint32(len(out))) //nolint:gosec // ≤ MaxMessage
	return out
}

// maskDoc appends the validated document (or array) doc with its string
// values masked, at any depth.
func maskDoc(dst, doc []byte, mask func([]byte) []byte) []byte {
	start, dst := bsoncore.AppendDocumentStart(dst)
	for rest := doc[4 : len(doc)-1]; len(rest) > 0; {
		e, r, _ := bsoncore.ReadElement(rest) // validated by ReadMessage
		rest = r
		switch v := e.Value(); v.Type {
		case bsoncore.TypeString:
			dst = bsoncore.AppendStringElement(dst, e.Key(), string(mask([]byte(v.StringValue()))))
		case bsoncore.TypeEmbeddedDocument, bsoncore.TypeArray:
			dst = maskDoc(bsoncore.AppendHeader(dst, v.Type, e.Key()), v.Data, mask)
		default:
			dst = append(dst, e...)
		}
	}
	dst, _ = bsoncore.AppendDocumentEnd(dst, start)
	return dst
}
