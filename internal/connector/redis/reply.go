package redis

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strconv"
)

// Reply bounds of ReadReply.
const (
	maxDepth = 128       // nested arrays
	maxLine  = 64 << 10  // a line with its type byte, without CRLF
	maxBulk  = 512 << 20 // Redis proto-max-bulk-len default
)

var (
	errReply = errors.New("redis: malformed reply")
	errDepth = errors.New("redis: reply nesting exceeds 128")
	errLine  = errors.New("redis: reply line exceeds 65536 bytes")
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
		return nil, errReply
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
	return nil, errReply
}

// readLine returns the next line without its CRLF. The slice is valid until
// the next read from r.
func readLine(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		line, err = readLongLine(r, line)
	}
	switch {
	case len(line) > maxLine+2:
		return nil, errLine
	case errors.Is(err, io.EOF) && len(line) == 0:
		return nil, io.EOF
	case err != nil:
		return nil, unexpected(err)
	case len(line) < 2 || line[len(line)-2] != '\r':
		return nil, errReply
	}
	return line[:len(line)-2], nil
}

// readLongLine reads the rest of a line longer than r's buffer, up to just
// past the line bound.
func readLongLine(r *bufio.Reader, head []byte) ([]byte, error) {
	line, err := bytes.Clone(head), bufio.ErrBufferFull
	for errors.Is(err, bufio.ErrBufferFull) && len(line) <= maxLine+2 {
		var more []byte
		more, err = r.ReadSlice('\n')
		line = append(line, more...)
	}
	return line, err
}

// parseInt parses a RESP integer: an optional minus and decimal digits.
func parseInt(b []byte) (int64, error) {
	if len(b) == 0 || b[0] == '+' {
		return 0, errReply
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return 0, errReply
	}
	return n, nil
}

func readBulk(r *bufio.Reader, header []byte) (any, error) {
	n, err := parseInt(header)
	switch {
	case err != nil || n < -1:
		return nil, errReply
	case n == -1:
		return nil, nil
	case n > maxBulk:
		return nil, errBulk
	}
	var b bytes.Buffer
	b.Grow(int(min(n, maxLine)))
	if _, err := io.CopyN(&b, r, n+2); err != nil {
		return nil, unexpected(err)
	}
	out := b.Bytes()
	if !bytes.HasSuffix(out, []byte("\r\n")) {
		return nil, errReply
	}
	return out[:n], nil
}

func readArray(r *bufio.Reader, header []byte, depth int) (any, error) {
	n, err := parseInt(header)
	switch {
	case err != nil || n < -1:
		return nil, errReply
	case n == -1:
		return nil, nil
	case depth > maxDepth:
		return nil, errDepth
	}
	out := make([]any, 0, min(n, 1024))
	for range n {
		v, err := readReply(r, depth)
		if err != nil {
			return nil, unexpected(err)
		}
		out = append(out, v)
	}
	return out, nil
}

// unexpected turns io.EOF inside a reply into io.ErrUnexpectedEOF.
func unexpected(err error) error {
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	return err
}
