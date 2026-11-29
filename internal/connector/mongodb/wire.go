package mongodb

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// Wire opcodes and the frame limit of the gateway.
const (
	OpReply      int32 = 1
	OpQuery      int32 = 2004
	OpCompressed int32 = 2012
	OpMsg        int32 = 2013
	MaxMessage         = 48 << 20
)

// OP_MSG flag bits. Bits 0–15 are required: an unknown one is an error.
const (
	ChecksumPresent uint32 = 1 << 0
	MoreToCome      uint32 = 1 << 1
	ExhaustAllowed  uint32 = 1 << 16
	flagRequired    uint32 = 0xffff
)

// OP_COMPRESSED compressors the gateway inflates.
const (
	compressorNoop byte = 0
	compressorZlib byte = 2
)

const headerLen = 16

// Kind-1 limits of one message: the server's maxWriteBatchSize and a cap on
// sections (the server refuses duplicate identifiers anyway).
const (
	maxDocuments = 100_000
	maxSequences = 64
)

// ErrRejected is a message that breaks the frame rules: the session closes.
var ErrRejected = errors.New("mongodb: message rejected")

// Header is the standard message header.
type Header struct{ Length, RequestID, ResponseTo, OpCode int32 }

// Sequence is an OP_MSG kind-1 section.
type Sequence struct {
	ID   string
	Docs []bson.Raw
}

// Message is a validated client message: an OP_MSG, an OP_QUERY handshake,
// or an OP_COMPRESSED OP_MSG judged as its inner message.
type Message struct {
	Header
	Raw        []byte     // the frame as received; a decompressed message is a rebuilt OP_MSG without checksum
	Flags      uint32     // OP_MSG flagBits
	Body       bson.Raw   // kind 0; the query document of an OP_QUERY
	Seqs       []Sequence // kind 1
	Compressed bool
}

func reject(reason string) error { return fmt.Errorf("%w: %s", ErrRejected, reason) }

var le = binary.LittleEndian

func i32(b []byte) int32 { return int32(le.Uint32(b)) } //nolint:gosec // wire int32

// ReadMessage reads and validates the next client message of r. It returns
// io.EOF at the end of the stream, io.ErrUnexpectedEOF for a cut message and
// ErrRejected for a message that breaks the frame rules; a header over
// MaxMessage or with an opcode other than OP_MSG, OP_QUERY, OP_COMPRESSED
// is rejected before its body is read.
func ReadMessage(r io.Reader) (Message, error) {
	var h [headerLen]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return Message{}, err
	}
	hdr := Header{Length: i32(h[0:]), RequestID: i32(h[4:]), ResponseTo: i32(h[8:]), OpCode: i32(h[12:])}
	if err := hdr.check(); err != nil {
		return Message{}, err
	}
	raw, err := readFull(r, h[:], int(hdr.Length))
	if err != nil {
		return Message{}, err
	}
	m := Message{Header: hdr, Raw: raw}
	switch hdr.OpCode {
	case OpMsg:
		err = m.parseMsg()
	case OpQuery:
		err = m.parseQuery()
	default:
		m, err = decompress(m)
	}
	if err != nil {
		return Message{}, err
	}
	return m, nil
}

// check rejects a length outside [16, MaxMessage] and opcodes other than
// OP_MSG, OP_QUERY and OP_COMPRESSED.
func (h Header) check() error {
	if h.Length < headerLen || h.Length > MaxMessage {
		return reject("message length")
	}
	if h.OpCode != OpMsg && h.OpCode != OpQuery && h.OpCode != OpCompressed {
		return reject(fmt.Sprintf("opcode %d", h.OpCode))
	}
	return nil
}

// readChunk is the largest piece readFull allocates before the bytes for it
// have arrived.
const readChunk = 64 << 10

// readFull returns prefix followed by bytes of r, n bytes in all. Up to
// readChunk bytes are read in place; a longer message is read in readChunk
// pieces and then joined, so memory follows the bytes that arrive (at most
// twice the message), not a declared length. io.EOF within the bytes is
// io.ErrUnexpectedEOF.
func readFull(r io.Reader, prefix []byte, n int) ([]byte, error) {
	if n <= readChunk {
		p := make([]byte, n)
		_, err := io.ReadFull(r, p[copy(p, prefix):])
		return p, unexpectedEOF(err)
	}
	var chunks [][]byte
	for got := len(prefix); got < n; {
		c := make([]byte, min(n-got, readChunk))
		if _, err := io.ReadFull(r, c); err != nil {
			return nil, unexpectedEOF(err)
		}
		chunks, got = append(chunks, c), got+len(c)
	}
	p := append(make([]byte, 0, n), prefix...)
	for _, c := range chunks {
		p = append(p, c...)
	}
	return p, nil
}

func unexpectedEOF(err error) error {
	if err == io.EOF {
		return io.ErrUnexpectedEOF
	}
	return err
}

// parseMsg reads the flags and sections of an OP_MSG; the checksum, when
// present, is left to the database.
func (m *Message) parseMsg() error {
	b := m.Raw[headerLen:]
	if len(b) < 4 {
		return reject("flags")
	}
	m.Flags = le.Uint32(b)
	if m.Flags&flagRequired&^(ChecksumPresent|MoreToCome) != 0 {
		return reject("required flag bit")
	}
	b = b[4:]
	if m.Flags&ChecksumPresent != 0 {
		if len(b) < 4 {
			return reject("checksum")
		}
		b = b[:len(b)-4]
	}
	for len(b) > 0 {
		var err error
		if b, err = m.section(b); err != nil {
			return err
		}
	}
	if m.Body == nil {
		return reject("no body section")
	}
	return nil
}

// section reads one section at the start of b and returns the rest.
func (m *Message) section(b []byte) ([]byte, error) {
	switch b[0] {
	case 0:
		d, rest, err := document(b[1:], "body")
		if err == nil && m.Body != nil {
			err = reject("two body sections")
		}
		m.Body = d
		return rest, err
	case 1:
		if len(b) < 5 || i32(b[1:]) < 5 || int(i32(b[1:])) > len(b)-1 {
			return nil, reject("sequence size")
		}
		if len(m.Seqs) == maxSequences {
			return nil, reject("too many sequences")
		}
		size := int(i32(b[1:]))
		s, err := sequence(b[5:1+size], maxDocuments-m.documents())
		m.Seqs = append(m.Seqs, s)
		return b[1+size:], err
	default:
		return nil, reject(fmt.Sprintf("section kind %d", b[0]))
	}
}

// documents is the number of kind-1 documents read so far.
func (m *Message) documents() int {
	n := 0
	for _, s := range m.Seqs {
		n += len(s.Docs)
	}
	return n
}

// sequence reads the identifier and at most limit documents of a kind-1
// section body.
func sequence(b []byte, limit int) (Sequence, error) {
	i := bytes.IndexByte(b, 0)
	if i < 0 {
		return Sequence{}, reject("sequence identifier")
	}
	s := Sequence{ID: string(b[:i])}
	for b = b[i+1:]; len(b) > 0; {
		if len(s.Docs) == limit {
			return Sequence{}, reject("too many documents")
		}
		d, rest, err := document(b, "sequence document")
		if err != nil {
			return Sequence{}, err
		}
		s.Docs, b = append(s.Docs, d), rest
	}
	return s, nil
}

// document reads one validated document at the start of b.
func document(b []byte, what string) (bson.Raw, []byte, error) {
	if len(b) < 5 || i32(b) < 5 || int(i32(b)) > len(b) {
		return nil, nil, reject(what + " length")
	}
	n := int(i32(b))
	if !validDocument(b[:n], 1) {
		return nil, nil, reject("invalid " + what)
	}
	return bson.Raw(b[:n]), b[n:], nil
}

// appendHeader appends a header with a zero length; finish sets it.
func appendHeader(dst []byte, requestID, responseTo, op int32) []byte {
	dst = le.AppendUint32(dst, 0)
	dst = le.AppendUint32(dst, uint32(requestID))  //nolint:gosec // wire int32
	dst = le.AppendUint32(dst, uint32(responseTo)) //nolint:gosec // wire int32
	return le.AppendUint32(dst, uint32(op))        //nolint:gosec // wire int32
}

func finish(dst []byte, start int) []byte {
	le.PutUint32(dst[start:], uint32(len(dst)-start)) //nolint:gosec // frames ≤ MaxMessage
	return dst
}

// AppendMsg appends an OP_MSG with flags and one body section.
func AppendMsg(dst []byte, requestID, responseTo int32, flags uint32, body bson.Raw) []byte {
	start := len(dst)
	dst = appendHeader(dst, requestID, responseTo, OpMsg)
	dst = le.AppendUint32(dst, flags)
	dst = append(append(dst, 0), body...)
	return finish(dst, start)
}

// AppendOpReply appends an OP_REPLY with one document, the answer to an
// OP_QUERY handshake.
func AppendOpReply(dst []byte, requestID, responseTo int32, doc bson.Raw) []byte {
	start := len(dst)
	dst = appendHeader(dst, requestID, responseTo, OpReply)
	dst = le.AppendUint32(dst, 0) // responseFlags
	dst = le.AppendUint64(dst, 0) // cursorID
	dst = le.AppendUint32(dst, 0) // startingFrom
	dst = le.AppendUint32(dst, 1) // numberReturned
	dst = append(dst, doc...)
	return finish(dst, start)
}
