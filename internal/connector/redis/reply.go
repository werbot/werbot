package redis

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strconv"
)

// Reply bounds of ReadReply and of the gateway's reply copier.
const (
	MaxDepth = 128       // nested aggregates
	MaxLine  = 64 << 10  // a line with its type byte, without CRLF
	MaxBulk  = 512 << 20 // Redis proto-max-bulk-len default
)

// Reply errors of ReadReply and of the gateway's reply copier.
var (
	ErrReply = errors.New("redis: malformed reply")
	ErrDepth = errors.New("redis: reply nesting exceeds 128")
	ErrLine  = errors.New("redis: reply line exceeds 65536 bytes")
	errBulk  = errors.New("redis: bulk reply exceeds 536870912 bytes")
)

// ReplyError is a RESP error reply ("-ERR text" → "ERR text"). ReadReply
// returns it as a value, not as its error.
type ReplyError string

func (e ReplyError) Error() string { return string(e) }

// ReadReply reads one RESP2 reply: a simple string is a string, an error a
// ReplyError, an integer an int64, a bulk string a []byte, a null bulk or
// array nil, an array a []any of these. Nesting is at most 128 arrays and
// a line at most 64 KiB; RESP3 types are errors. A declared length or count
// never allocates more than the bytes that arrived. io.EOF means no reply
// started; a reply cut short is io.ErrUnexpectedEOF.
func ReadReply(r *bufio.Reader) (any, error) {
	return readReply(r, 0)
}

func readReply(r *bufio.Reader, depth int) (any, error) {
	line, err := readLine(r)
	if err != nil {
		return nil, err
	}
	if len(line) == 0 {
		return nil, ErrReply
	}
	switch body := line[1:]; line[0] {
	case '+':
		return string(body), nil
	case '-':
		return ReplyError(body), nil
	case ':':
		return parseInt(body)
	case '$':
		return readBulk(r, body)
	case '*':
		return readArray(r, body, depth+1)
	}
	return nil, ErrReply
}

// readLine returns the next line without its CRLF. The slice is valid until
// the next read from r.
func readLine(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		line, err = ReadLongLine(r, line)
	}
	switch {
	case len(line) > MaxLine+2:
		return nil, ErrLine
	case errors.Is(err, io.EOF) && len(line) == 0:
		return nil, io.EOF
	case err != nil:
		return nil, Unexpected(err)
	case len(line) < 2 || line[len(line)-2] != '\r':
		return nil, ErrReply
	}
	return line[:len(line)-2], nil
}

// ReadLongLine reads the rest of a line longer than r's buffer, whose
// first part is head, up to just past the line bound.
func ReadLongLine(r *bufio.Reader, head []byte) ([]byte, error) {
	line, err := bytes.Clone(head), bufio.ErrBufferFull
	for errors.Is(err, bufio.ErrBufferFull) && len(line) <= MaxLine+2 {
		var more []byte
		more, err = r.ReadSlice('\n')
		line = append(line, more...)
	}
	return line, err
}

// parseInt parses a RESP integer: an optional minus and decimal digits.
func parseInt(b []byte) (int64, error) {
	if len(b) == 0 || b[0] == '+' {
		return 0, ErrReply
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return 0, ErrReply
	}
	return n, nil
}

func readBulk(r *bufio.Reader, header []byte) (any, error) {
	n, err := parseInt(header)
	switch {
	case err != nil || n < -1:
		return nil, ErrReply
	case n == -1:
		return nil, nil
	case n > MaxBulk:
		return nil, errBulk
	}
	var b bytes.Buffer
	b.Grow(int(min(n, MaxLine)))
	if _, err := io.CopyN(&b, r, n+2); err != nil {
		return nil, Unexpected(err)
	}
	out := b.Bytes()
	if !bytes.HasSuffix(out, []byte("\r\n")) {
		return nil, ErrReply
	}
	return out[:n], nil
}

func readArray(r *bufio.Reader, header []byte, depth int) (any, error) {
	n, err := parseInt(header)
	switch {
	case err != nil || n < -1:
		return nil, ErrReply
	case n == -1:
		return nil, nil
	case depth > MaxDepth:
		return nil, ErrDepth
	}
	out := make([]any, 0, min(n, 1024))
	for range n {
		v, err := readReply(r, depth)
		if err != nil {
			return nil, Unexpected(err)
		}
		out = append(out, v)
	}
	return out, nil
}

// Unexpected turns io.EOF inside a reply into io.ErrUnexpectedEOF.
func Unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
